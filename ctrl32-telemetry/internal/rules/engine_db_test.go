package rules

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type slowCommander struct {
	mu          sync.Mutex
	begun, done int
	slow        time.Duration
}

func (c *slowCommander) RunCommand(context.Context, CommandRequest) (CommandResult, error) {
	c.mu.Lock()
	c.begun++
	d := c.slow
	c.mu.Unlock()
	time.Sleep(d)
	c.mu.Lock()
	c.done++
	c.mu.Unlock()
	return CommandResult{ID: "c", Status: "sent"}, nil
}

func (c *slowCommander) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.begun, c.done
}

// A rule that is disabled sends no command any more (audit, phase 13): an action waiting for a free worker is
// cancelled, a command already on its way is finished before the retiring returns, and a rule retired by another
// server process is caught by the check before the command. Needs a database with the schema (CTRL32_TEST_DB).
func TestRetiredRuleSendsNoCommandDB(t *testing.T) {
	url := os.Getenv("CTRL32_TEST_DB")
	if url == "" {
		t.Skip("CTRL32_TEST_DB not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var org string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM core.organization ORDER BY created_at LIMIT 1`).Scan(&org); err != nil {
		t.Skip("no organization in the database: ", err)
	}
	name := fmt.Sprintf("retire-probe-%d", time.Now().UnixNano()%1000000)
	spec := `{"inputs":[{"name":"t","datastream_id":"00000000-0000-7000-8000-000000000001"}],"match":"all",
		"conditions":[{"input":"t","op":">","value":1}],
		"actions":[{"type":"command","device_id":"00000000-0000-7000-8000-000000000002","key":"pump","value":true}]}`
	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO core.rule (org_id, name, spec) VALUES ($1::uuid, $2, $3::jsonb) RETURNING id::text`, org, name, spec).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM core.rule_run WHERE rule_id = $1::uuid`, id)
		_, _ = pool.Exec(ctx, `DELETE FROM core.rule WHERE id = $1::uuid`, id)
	}()
	e := New(pool, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	cmd := &slowCommander{}
	e.Commander = cmd
	enable := func(on bool) {
		if _, err := pool.Exec(ctx, `UPDATE core.rule SET enabled = $2 WHERE id = $1::uuid`, id, on); err != nil {
			t.Fatal(err)
		}
	}
	get := func() *rule {
		e.reload(ctx)
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.rules[id] == nil {
			t.Fatal("the rule is not loaded")
		}
		return e.rules[id]
	}
	busy := func(n int) {
		for i := 0; i < n; i++ {
			e.sem <- struct{}{}
		}
	}
	free := func(n int) {
		for i := 0; i < n; i++ {
			<-e.sem
		}
	}
	idle := func() {
		for i := 0; i < 200; i++ {
			e.mu.Lock()
			n := len(e.runs)
			e.mu.Unlock()
			if n == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("a run did not end")
	}
	lastStatus := func() string {
		var s string
		_ = pool.QueryRow(ctx, `SELECT coalesce(actions->0->>'status', '') FROM core.rule_run WHERE rule_id = $1::uuid ORDER BY fired_at DESC, id DESC LIMIT 1`, id).Scan(&s)
		return s
	}
	vals := map[string]float64{"t": 2}

	// 1. the action waits for a free worker; the rule is disabled meanwhile
	r := get()
	busy(cap(e.sem))
	e.fire(ctx, r, "enter", vals, time.Now())
	enable(false)
	e.Retire(ctx, id)
	free(cap(e.sem))
	idle()
	if b, _ := cmd.counts(); b != 0 {
		t.Fatalf("a waiting command of a disabled rule was sent (%d)", b)
	}
	if s := lastStatus(); s != "cancelled" {
		t.Fatalf("the run records %q, want cancelled", s)
	}

	// 2. the command is on its way; retiring returns only when it is finished
	enable(true)
	r = get()
	cmd.slow = 300 * time.Millisecond
	e.fire(ctx, r, "enter", vals, time.Now())
	for i := 0; i < 200; i++ {
		if b, _ := cmd.counts(); b == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	enable(false)
	e.Retire(ctx, id)
	if b, d := cmd.counts(); b != 1 || d != 1 {
		t.Fatalf("retiring returned with %d commands begun and %d finished, want 1 and 1", b, d)
	}
	idle()
	if s := lastStatus(); s != "done" {
		t.Fatalf("the run of the finished command records %q, want done", s)
	}

	// 3. another server process disabled the rule: this engine still holds it, the database is asked before sending
	enable(true)
	r = get()
	cmd.slow = 0
	busy(cap(e.sem))
	e.fire(ctx, r, "enter", vals, time.Now())
	enable(false)
	free(cap(e.sem))
	idle()
	if b, _ := cmd.counts(); b != 1 {
		t.Fatalf("a command of a rule disabled elsewhere was sent (%d begun in all, want 1)", b)
	}

	// 4. a new version cancels what waits for the old one
	enable(true)
	r = get()
	busy(cap(e.sem))
	e.fire(ctx, r, "enter", vals, time.Now())
	if _, err := pool.Exec(ctx, `UPDATE core.rule SET version = version + 1 WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	e.reload(ctx)
	free(cap(e.sem))
	idle()
	if b, _ := cmd.counts(); b != 1 {
		t.Fatalf("a command of an old version was sent (%d begun in all, want 1)", b)
	}
}
