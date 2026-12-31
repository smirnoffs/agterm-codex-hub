// Command agterm-codex-hub runs a project board and one agterm session per Codex turn.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/umputun/agterm-hub/app/agterm"
)

type hub struct {
	*ledger
	client                 *agterm.Client
	session, binary, codex string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, terminal(err.Error()))
		os.Exit(1)
	}
}

func findCodex(home string) (string, error) {
	// An agterm command session can have a different PATH from the launching shell.
	data, readErr := os.ReadFile(filepath.Join(home, ".config", "agterm-codex-hub", "codex-path")) //nolint:gosec // user-owned configuration
	if readErr == nil {
		executable := strings.TrimSpace(string(data))
		if !filepath.IsAbs(executable) {
			return "", errors.New("codex-path must contain an absolute executable path")
		}
		resolved, lookupErr := exec.LookPath(executable)
		if lookupErr != nil {
			return "", fmt.Errorf("configured Codex executable: %w", lookupErr)
		}
		return resolved, nil
	}
	if !errors.Is(readErr, os.ErrNotExist) {
		return "", fmt.Errorf("read codex-path: %w", readErr)
	}
	path, err := exec.LookPath("codex")
	if err != nil {
		path, err = exec.LookPath(filepath.Join(home, ".local", "bin", "codex"))
	}
	if err != nil {
		return "", fmt.Errorf("find Codex CLI: %w", err)
	}
	return path, nil
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "--help" {
		fmt.Println("agterm-codex-hub open | tasks | task NUMBER | new MESSAGE | reply TASK MESSAGE | stop TASK | doctor")
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home: %w", err)
	}
	project, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("project: %w", err)
	}
	project, err = filepath.EvalSymlinks(project)
	if err != nil {
		return fmt.Errorf("resolve project: %w", err)
	}
	binary, err := os.Executable()
	if err != nil {
		return fmt.Errorf("executable: %w", err)
	}
	codex, err := findCodex(home)
	if err != nil {
		return err
	}
	window, session, socket := os.Getenv("AGTERM_WINDOW_ID"), os.Getenv("AGTERM_SESSION_ID"), os.Getenv("AGTERM_SOCKET")
	if window == "" || session == "" || socket == "" {
		return errors.New("run this command inside an agterm session in your project directory")
	}
	client := agterm.New(socket)
	if args[0] == "doctor" {
		version, e := client.Version(ctx)
		if e != nil {
			return fmt.Errorf("agterm: %w", e)
		}
		fmt.Printf("agterm %s\nCodex %s\nProject %s\n", version, codex, project)
		check := exec.CommandContext(ctx, codex, "login", "status") //nolint:gosec // local Codex installation
		check.Stdout, check.Stderr = os.Stdout, os.Stderr
		if e = check.Run(); e != nil {
			return fmt.Errorf("check Codex sign-in: %w", e)
		}
		return nil
	}
	dir := filepath.Join(home, "Library", "Application Support", "agterm-codex-hub")
	db, err := connect(ctx, dir, project, window)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	h := &hub{db, client, session, binary, codex}
	return h.command(ctx, args)
}

func (h *hub) command(ctx context.Context, args []string) error {
	if err := h.recoverLost(ctx); err != nil {
		return err
	}
	switch args[0] {
	case "open":
		return h.board(ctx)
	case "tasks":
		return h.printTasks(ctx, 0)
	case "new":
		return h.dispatch(ctx, 0, strings.Join(args[1:], " "), token())
	}
	if len(args) < 2 {
		return errors.New("expected a task number, see --help")
	}
	n, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || n <= 0 {
		return errors.New("expected a positive task number")
	}
	switch args[0] {
	case "worker":
		return h.worker(ctx, n)
	case "task":
		return h.printTasks(ctx, n)
	case "stop", "reply":
		rows, e := h.list(ctx, n)
		if e != nil {
			return e
		}
		if len(rows) == 0 {
			return errors.New("unknown task")
		}
		if args[0] == "stop" {
			return h.stop(ctx, rows[0].ID)
		}
		return h.dispatch(ctx, rows[0].ID, strings.Join(args[2:], " "), token())
	}
	return errors.New("unknown command, see --help")
}

func (h *hub) printTasks(ctx context.Context, id int64) error {
	rows, err := h.list(ctx, id)
	if err != nil {
		return err
	}
	if id != 0 && len(rows) == 0 {
		return errors.New("unknown task")
	}
	for _, t := range rows {
		fmt.Printf("#%d · %s · %s\n", t.Task, t.State, terminal(t.Prompt))
		if id != 0 {
			fmt.Printf("Session %s · thread %s\n%s\n%s\n", terminal(t.Session), terminal(t.Thread), terminal(t.Activity), terminal(t.Reply))
		}
	}
	return nil
}

func (h *hub) dispatch(ctx context.Context, previous int64, message, request string) error {
	id, err := h.queue(ctx, previous, message, request)
	if err != nil {
		return err
	}
	// Never interpolate prompts into a terminal command or inspect another pane's input.
	command := fmt.Sprintf("'%s' worker %d", strings.ReplaceAll(h.binary, "'", "'\\''"), id)
	_, err = h.client.NewSession(ctx, agterm.NewSession{Window: h.window, Workspace: "Codex", Cwd: h.project, Name: fmt.Sprintf("Codex · %d", id), Command: command})
	if err != nil {
		_ = h.change(context.WithoutCancel(ctx), id, "UPDATE turns SET state='failed',activity='Session launch failed' WHERE state='starting'")
		return fmt.Errorf("start agterm session: %w", err)
	}
	fmt.Printf("Started turn %d\n", id)
	return nil
}
