package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/umputun/agterm-hub/app/agterm"
)

var threadID = regexp.MustCompile("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")

type event struct {
	Type    string
	Thread  string `json:"thread_id"`
	Item    struct{ Type, Text string }
	Error   struct{ Message string }
	Message string
}

func terminal(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func (t *turn) consume(e event) error {
	switch e.Type {
	case "thread.started":
		if !threadID.MatchString(e.Thread) || t.Thread != "" && t.Thread != e.Thread {
			return errors.New("unexpected Codex thread")
		}
		t.Thread = e.Thread
	case "turn.started":
		t.Activity = "Working"
	case "item.started":
		t.Activity = strings.ReplaceAll(e.Item.Type, "_", " ")
	case "item.completed":
		if e.Item.Type == "agent_message" {
			if t.Reply != "" {
				t.Reply += "\n\n"
			}
			t.Reply += e.Item.Text
			fmt.Println(terminal(e.Item.Text))
		}
		t.Activity = "Working"
	case "turn.completed":
		t.Activity = "Turn completed"
	case "turn.failed":
		return fmt.Errorf("task failed: %s", e.Error.Message)
	case "error":
		t.Activity = e.Message
	}
	return nil
}

func (l *ledger) readEvents(ctx context.Context, r io.Reader, t *turn) error {
	scan := bufio.NewScanner(r)
	scan.Buffer(nil, 16<<20)
	done := false
	for scan.Scan() {
		var e event
		if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
			return fmt.Errorf("decode Codex event: %w", err)
		}
		if err := t.consume(e); err != nil {
			return err
		}
		if e.Type == "turn.completed" {
			done = true
		}
		if err := l.change(ctx, t.ID, `UPDATE turns SET thread=?,activity=?,reply=?,updated=unixepoch() WHERE state='running'`, t.Thread, t.Activity, t.Reply); err != nil {
			return err
		}
	}
	if err := scan.Err(); err != nil {
		return fmt.Errorf("read Codex output: %w", err)
	}
	if !done || t.Thread == "" {
		return fmt.Errorf("worker stopped before completion (%s)", t.Activity)
	}
	return nil
}

func (l *ledger) execute(ctx context.Context, codex string, t *turn) error {
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	args := []string{"exec", "--json", "--sandbox", "workspace-write", "--skip-git-repo-check"}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve model setting: %w", err)
	}
	model, err := os.ReadFile(filepath.Join(home, ".config", "agterm-codex-hub", "model")) //nolint:gosec // user setting
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read model setting: %w", err)
	}
	if name := strings.TrimSpace(string(model)); name != "" {
		args = append(args, "--model", name)
	}
	if t.Thread != "" {
		if !threadID.MatchString(t.Thread) {
			return errors.New("invalid saved thread")
		}
		args = append(args, "resume", t.Thread)
	}
	run := exec.CommandContext(runCtx, codex, append(args, "-")...) //nolint:gosec // resolved locally, no model-controlled command
	run.Dir = l.project
	run.Stdin = strings.NewReader(t.Prompt)
	run.Stderr = os.Stderr
	run.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	run.Cancel = func() error { return syscall.Kill(-run.Process.Pid, syscall.SIGKILL) }
	run.WaitDelay = time.Second
	// Let os/exec own stdout and drain it before Wait returns.
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close() }()
	run.Stdout = writer
	if err = run.Start(); err != nil {
		return fmt.Errorf("start Codex: %w", err)
	}
	waited := make(chan error, 1)
	go func() {
		waitErr := run.Wait()
		_ = writer.Close()
		waited <- waitErr
	}()
	err = l.readEvents(ctx, reader, t)
	if err != nil {
		_ = reader.Close()
		stop()
	}
	exit := <-waited
	if err != nil {
		return err
	}
	if exit != nil {
		return fmt.Errorf("worker exit: %w", exit)
	}
	return nil
}

func (h *hub) worker(ctx context.Context, id int64) error {
	var t turn
	err := h.GetContext(ctx, &t, "UPDATE turns SET state='running',session=?,updated=unixepoch() WHERE id=? AND project=? AND window=? AND state='starting' RETURNING "+fields, h.session, id, h.project, h.window)
	if err != nil {
		return fmt.Errorf("claim turn: %w", err)
	}
	_ = h.client.SetStatus(ctx, agterm.Status{Window: h.window, Session: h.session, Status: agterm.StatusActive})
	fmt.Printf("Task #%d · turn %d\n", t.Task, t.ID)
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-ticker.C:
				if h.change(work, id, "UPDATE turns SET updated=unixepoch() WHERE state='running'") != nil {
					cancel()
					return
				}
			}
		}
	}()
	err = h.execute(work, h.codex, &t)
	state, detail := "completed", "Turn completed"
	if err != nil {
		state, detail = "failed", err.Error()
	}
	if work.Err() != nil {
		state, detail = "interrupted", "Worker stopped"
	}
	cancel()
	if save := h.finish(context.WithoutCancel(ctx), id, state, detail); save != nil {
		return save
	}
	return err
}
