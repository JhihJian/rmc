/**
 * rmc-local-bash：把 pi 的 bash 工具与 `!` 命令路由到 rmc（SSH localhost + tmux）执行。
 *
 * 效果：本机命令也运行在一个专属 tmux 会话里，
 *   - 人可 `tmux attach -t <session>` 旁观每条命令的实时执行过程；
 *   - 超时或被 Esc 中止的命令留在窗口里继续跑，不丢状态；
 *   - pi 会话退出时自动清理对应的 tmux 会话。
 *
 * 前置条件：PATH 中有 rmc 二进制，且 `ssh <host>` 免密可用。
 * 环境变量：RMC_LOCAL_BIN（默认 rmc）、RMC_LOCAL_HOST（默认 localhost）。
 *
 * 部署：符号链接或复制到 ~/.pi/agent/extensions/rmc-local-bash.ts。
 */
import {
	type BashOperations,
	type ExtensionAPI,
	createBashToolDefinition,
} from "@earendil-works/pi-coding-agent";
import { spawn } from "node:child_process";

const RMC_BIN = process.env.RMC_LOCAL_BIN ?? "rmc";
const RMC_HOST = process.env.RMC_LOCAL_HOST ?? "localhost";

type RmcReply = {
	output?: string;
	timed_out?: boolean;
	exit_code?: number;
	mode?: string;
	session?: string;
	window?: number;
};

type RmcResult = { text: string; isError: boolean; window?: number };

function shq(value: string): string {
	return "'" + value.replaceAll("'", "'\\''") + "'";
}

/** rmc 子进程封装。一个 pi 会话一个进程，全部命令复用同一条 stdio 通道。 */
class RmcClient {
	child: ReturnType<typeof spawn> | undefined;
	private ready: Promise<void> | undefined;
	private readyResolve: (() => void) | undefined;
	private pending = new Map<number, (r: RmcResult) => void>();
	private nextId = 2; // 1 留给 initialize
	private stderrTail = "";
	lastSession: string | undefined;

	private ensure(): Promise<void> {
		if (this.ready && this.child && this.child.exitCode === null) return this.ready;

		const child = spawn(RMC_BIN, [], { stdio: ["pipe", "pipe", "pipe"] });
		this.child = child;
		this.pending.clear();
		this.readyResolve = undefined;

		child.stderr?.setEncoding("utf8");
		child.stderr?.on("data", (chunk: string) => {
			this.stderrTail = (this.stderrTail + chunk).slice(-4096);
		});

		child.stdout?.setEncoding("utf8");
		let lineBuf = "";
		child.stdout?.on("data", (chunk: string) => {
			lineBuf += chunk;
			for (;;) {
				const i = lineBuf.indexOf("\n");
				if (i < 0) break;
				const line = lineBuf.slice(0, i).trim();
				lineBuf = lineBuf.slice(i + 1);
				if (!line) continue;
				try {
					this.dispatch(JSON.parse(line));
				} catch {
					// 非法行忽略
				}
			}
		});

		child.on("error", () => {
			// spawn 失败（如 ENOENT）：close 随后触发，统一走失败路径
		});

		child.on("close", (code) => {
			if (this.child === child) {
				this.child = undefined;
				this.ready = undefined;
			}
			const tail = this.stderrTail.trim();
			const message =
				`rmc 进程已退出（code=${code ?? "?"}）` + (tail ? `：${tail.split("\n").pop()}` : "");
			for (const resolve of this.pending.values()) resolve({ text: message, isError: true });
			this.pending.clear();
		});

		this.ready = new Promise<void>((resolve, reject) => {
			this.readyResolve = resolve;
			child.once("close", () => reject(new Error(`rmc 无法启动（${RMC_BIN}）`)));
		});
		child.stdin?.write(
			JSON.stringify({
				jsonrpc: "2.0",
				id: 1,
				method: "initialize",
				params: {
					protocolVersion: "2024-11-05",
					capabilities: {},
					clientInfo: { name: "pi-rmc-local", version: "0.1.0" },
				},
			}) + "\n",
		);
		return this.ready;
	}

	private dispatch(msg: any): void {
		const id = typeof msg?.id === "number" ? msg.id : undefined;
		if (id === 1) {
			this.readyResolve?.();
			this.readyResolve = undefined;
			this.child?.stdin?.write(JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }) + "\n");
			return;
		}
		if (id === undefined) return;
		const resolve = this.pending.get(id);
		if (!resolve) return;
		this.pending.delete(id);

		if (msg.error) {
			resolve({ text: "rmc 协议错误: " + JSON.stringify(msg.error), isError: true });
			return;
		}
		const result = msg.result ?? {};
		const content = Array.isArray(result.content) ? result.content : [];
		const text = content
			.filter((c: any) => c?.type === "text" && typeof c.text === "string")
			.map((c: any) => c.text)
			.join("\n");
		const r: RmcResult = { text, isError: result.isError === true };
		try {
			const reply = JSON.parse(text) as RmcReply;
			if (typeof reply.session === "string") this.lastSession = reply.session;
			if (typeof reply.window === "number") r.window = reply.window;
		} catch {
			// 错误消息不是 JSON，忽略
		}
		resolve(r);
	}

	async call(name: string, args: Record<string, unknown>, signal?: AbortSignal): Promise<RmcResult> {
		await this.ensure();
		const id = this.nextId++;
		const req = JSON.stringify({
			jsonrpc: "2.0",
			id,
			method: "tools/call",
			params: { name, arguments: args },
		});

		return new Promise<RmcResult>((resolve, reject) => {
			let settled = false;
			const onAbort = () => {
				if (settled) return;
				settled = true;
				this.pending.delete(id);
				reject(new Error("aborted"));
			};
			if (signal?.aborted) return onAbort();
			signal?.addEventListener("abort", onAbort, { once: true });

			this.pending.set(id, (r) => {
				if (settled) {
					// Esc 中止后迟到的结果：命令可能仍在窗口里跑，回收窗口避免占满槽位
					if (!r.isError && r.window !== undefined) {
						this.call("kill", { host: RMC_HOST, window: r.window }).catch(() => {});
					}
					return;
				}
				settled = true;
				signal?.removeEventListener("abort", onAbort);
				resolve(r);
			});

			const stdin = this.child?.stdin;
			if (!stdin) {
				signal?.removeEventListener("abort", onAbort);
				reject(new Error("rmc 通道已关闭"));
				return;
			}
			stdin.write(req + "\n");
		});
	}

	/** 最近一条 stderr 诊断信息，用于通道未启动时的提示。 */
	lastError(): string {
		const tail = this.stderrTail.trim();
		return tail ? tail.split("\n").pop() ?? "" : "";
	}

	/** 会话退出时清理：先删整个 tmux 会话，再停进程。 */
	async shutdown(): Promise<void> {
		const child = this.child;
		if (!child || child.exitCode !== null) return;
		try {
			await Promise.race([
				this.call("kill", { host: RMC_HOST }),
				new Promise((_, reject) => setTimeout(() => reject(new Error("shutdown timeout")), 8000)),
			]);
		} catch {
			// 忽略，随后直接杀进程
		}
		await new Promise((r) => setTimeout(r, 300));
		child.kill();
	}
}

/** 组装远端脚本：进目录、透传 PI_* 环境变量、用 bash 保持语义。 */
function buildPrelude(cwd: string, env?: Record<string, string | undefined>): string {
	const lines = [`cd ${shq(cwd)} || { echo "cd: 无法进入 ${cwd}" >&2; exit 1; }`];
	const exports: string[] = [];
	for (const [k, v] of Object.entries(env ?? {})) {
		if (k.startsWith("PI_") && v !== undefined) exports.push(`${k}=${shq(v)}`);
	}
	if (exports.length > 0) lines.push("export " + exports.join(" "));
	return lines.join("\n") + "\n";
}

function rmcBashOperations(client: RmcClient): BashOperations {
	return {
		exec: async (command, cwd, { onData, signal, timeout, env }) => {
			const timeoutSeconds =
				timeout === undefined ? undefined : Math.min(3600, Math.max(1, Math.round(timeout)));
			const remote = buildPrelude(cwd, env) + "bash -c " + shq(command);
			const r = await client.call(
				"exec",
				{
					host: RMC_HOST,
					command: remote,
					...(timeoutSeconds !== undefined ? { timeout_seconds: timeoutSeconds } : {}),
				},
				signal,
			);
			if (r.isError) throw new Error(r.text);

			let reply: RmcReply = {};
			try {
				reply = JSON.parse(r.text) as RmcReply;
			} catch {
				reply = {};
			}
			// 先交付已捕获的输出再抛超时，built-in 工具会把两者拼进同一条结果
			if (typeof reply.output === "string" && reply.output.length > 0) {
				onData(Buffer.from(reply.output, "utf8"));
			}
			if (reply.timed_out) {
				throw new Error(`timeout:${timeoutSeconds ?? 120}`);
			}
			return { exitCode: typeof reply.exit_code === "number" ? reply.exit_code : 0 };
		},
	};
}

export default function (pi: ExtensionAPI) {
	const client = new RmcClient();
	const baseBash = createBashToolDefinition(process.cwd());

	pi.registerTool({
		...baseBash,
		description:
			baseBash.description + "（本机命令经 rmc 在专属 tmux 会话中执行，人可 attach 旁观全程）",
		async execute(id, params, signal, onUpdate, ctx) {
			const tool = createBashToolDefinition(ctx.cwd, { operations: rmcBashOperations(client) });
			return tool.execute(id, params, signal, onUpdate, ctx);
		},
	});

	pi.on("user_bash", async () => {
		return { operations: rmcBashOperations(client) };
	});

	pi.on("session_shutdown", async () => {
		await client.shutdown();
	});

	pi.registerCommand("rmc-local", {
		description: "查看本机 bash 的 rmc/tmux 执行通道状态",
		handler: async (_args, ctx) => {
			const alive = client.child !== undefined && client.child.exitCode === null;
			if (alive) {
				const s = client.lastSession;
				ctx.ui.notify(
					s
						? `rmc 通道正常，tmux 会话 ${s}。旁观：tmux attach -r -t ${s}`
						: "rmc 通道正常，尚未创建 tmux 会话（首次执行命令后生成）。",
					"info",
				);
			} else {
				const tail = client.lastError();
				ctx.ui.notify(
					"rmc 通道未运行（首次执行命令时自动启动）。" + tail,
					"info",
				);
			}
		},
	});
}
