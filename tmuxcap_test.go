package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTmuxCapabilityCachesResult(t *testing.T) {
	calls := 0
	c := &tmuxCapability{
		entries: map[string]tmuxEntry{},
		now:     time.Now,
		detect: func(context.Context, string) (bool, error) {
			calls++
			return true, nil
		},
	}

	for i := 0; i < 3; i++ {
		has, err := c.Has(context.Background(), "nm21")
		if err != nil {
			t.Fatalf("Has: %v", err)
		}
		if !has {
			t.Fatal("want true")
		}
	}
	if calls != 1 {
		t.Fatalf("detect called %d times, want 1 (cached)", calls)
	}
}

func TestTmuxCapabilityExpires(t *testing.T) {
	calls := 0
	now := time.Unix(1000, 0)
	c := &tmuxCapability{
		entries: map[string]tmuxEntry{},
		now:     func() time.Time { return now },
		detect: func(context.Context, string) (bool, error) {
			calls++
			return false, nil
		},
	}

	if _, err := c.Has(context.Background(), "h"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(tmuxCacheTTL - time.Second)
	if _, err := c.Has(context.Background(), "h"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("detect called %d times within TTL, want 1", calls)
	}

	now = now.Add(2 * time.Second)
	if _, err := c.Has(context.Background(), "h"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("detect called %d times after TTL, want 2", calls)
	}
}

func TestTmuxCapabilityInvalidate(t *testing.T) {
	calls := 0
	c := &tmuxCapability{
		entries: map[string]tmuxEntry{},
		now:     time.Now,
		detect: func(context.Context, string) (bool, error) {
			calls++
			return true, nil
		},
	}

	if _, err := c.Has(context.Background(), "h"); err != nil {
		t.Fatal(err)
	}
	c.Invalidate("h")
	if _, err := c.Has(context.Background(), "h"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("detect called %d times after invalidate, want 2", calls)
	}
}

func TestTmuxCapabilityPropagatesError(t *testing.T) {
	c := &tmuxCapability{
		entries: map[string]tmuxEntry{},
		now:     time.Now,
		detect: func(context.Context, string) (bool, error) {
			return false, errors.New("host unreachable")
		},
	}

	if _, err := c.Has(context.Background(), "h"); err == nil {
		t.Fatal("want error, got nil")
	}
	// 失败不应写入缓存。
	if len(c.entries) != 0 {
		t.Fatal("failed detection must not be cached")
	}
}

func TestTmuxCapabilitySeparatesHosts(t *testing.T) {
	seen := map[string]bool{}
	c := &tmuxCapability{
		entries: map[string]tmuxEntry{},
		now:     time.Now,
		detect: func(_ context.Context, host string) (bool, error) {
			seen[host] = true
			return host == "with-tmux", nil
		},
	}

	if has, _ := c.Has(context.Background(), "with-tmux"); !has {
		t.Fatal("want true for with-tmux")
	}
	if has, _ := c.Has(context.Background(), "without-tmux"); has {
		t.Fatal("want false for without-tmux")
	}
	if len(seen) != 2 {
		t.Fatalf("checked %d hosts, want 2", len(seen))
	}
}
