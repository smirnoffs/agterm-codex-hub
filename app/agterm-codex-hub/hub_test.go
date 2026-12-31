package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/umputun/agterm-hub/app/agterm"
)

const thread = "00000000-1111-2222-3333-444444444444"

func database(t *testing.T, dir, project, window string) *ledger {
	t.Helper()
	l, err := connect(t.Context(), dir, project, window)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, l.Close()) })
	return l
}

func TestScopeAndRecovery(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	l := database(t, dir, "a", "w")
	id, err := l.queue(ctx, 0, "hello", "key")
	require.NoError(t, err)
	_, err = l.queue(ctx, 0, "hello", "key")
	require.ErrorIs(t, err, errChanged)
	for _, other := range []*ledger{database(t, dir, "b", "w"), database(t, dir, "a", "v")} {
		rows, e := other.list(ctx, 0)
		require.NoError(t, e)
		require.Empty(t, rows)
		require.ErrorIs(t, other.stop(ctx, id), errChanged)
	}
	require.NoError(t, l.change(ctx, id, "UPDATE turns SET updated=0 WHERE state='starting'"))
	require.NoError(t, l.recoverLost(ctx))
	rows, err := l.list(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "interrupted", rows[0].State)
	_, err = l.queue(ctx, id, "retry", "key2")
	require.ErrorIs(t, err, errChanged)
}

func TestWorkerAndResume(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	l := database(t, dir, dir, "w")
	path := filepath.Join(dir, "codex")
	const fake = `#!/bin/sh
set -eu
test "$1" = exec
case "$(cat)" in
 'first; $(exit 11)') test "$5" = "--skip-git-repo-check" ;;
 'second') test "$6" = resume && test "$7" = "` + thread + `" || exit 12 ;;
 *) exit 13 ;;
esac
echo '{"type":"thread.started","thread_id":"` + thread + `"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}'
echo '{"type":"turn.completed"}'
`
	require.NoError(t, os.WriteFile(path, []byte(fake), 0o700)) //nolint:gosec // executable test fixture
	h := &hub{ledger: l, client: agterm.New(filepath.Join(dir, "missing")), session: "s", codex: path}
	id, err := l.queue(ctx, 0, "first; $(exit 11)", "1")
	require.NoError(t, err)
	require.NoError(t, h.worker(ctx, id))
	require.Error(t, h.worker(ctx, id))
	next, err := l.queue(ctx, id, "second", "2")
	require.NoError(t, err)
	_, err = l.queue(ctx, id, "duplicate", "3")
	require.ErrorIs(t, err, errChanged)
	require.NoError(t, h.worker(ctx, next))
	rows, err := l.list(ctx, id)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.Equal(t, thread, r.Thread)
		require.Equal(t, "completed", r.State)
		require.Equal(t, "ok", r.Reply)
		require.Equal(t, "s", r.Session)
	}
	cancelID, err := l.queue(ctx, next, "cancel", "4")
	require.NoError(t, err)
	require.NoError(t, l.change(ctx, cancelID, "UPDATE turns SET state='running' WHERE state='starting'"))
	require.NoError(t, l.stop(ctx, cancelID))
	require.NoError(t, l.finish(ctx, cancelID, "completed", ""))
	rows, err = l.list(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, "canceled", rows[0].State)
}

func TestTruncatedOrFailedStream(t *testing.T) {
	dir := t.TempDir()
	l := database(t, dir, dir, "w")
	id, err := l.queue(t.Context(), 0, "test", "a")
	require.NoError(t, err)
	require.NoError(t, l.change(t.Context(), id, "UPDATE turns SET state='running' WHERE state='starting'"))
	for _, input := range []string{`{"type":"thread.started","thread_id":"` + thread + `"}`, `{"type":"turn.failed","error":{"message":"no"}}`, `{"type":"thread.started","thread_id":"other"}`, "malformed"} {
		require.Error(t, l.readEvents(t.Context(), strings.NewReader(input), &turn{ID: id}))
	}
	require.Equal(t, "alert", terminal("\x1balert\x07"))
}

func TestBoardAccess(t *testing.T) {
	dir := t.TempDir()
	h := hub{ledger: database(t, dir, dir, "w")}
	handler := h.handler("localhost", "secret")
	for _, tc := range []struct {
		host, origin, key string
		status            int
	}{
		{"localhost", "http://localhost", "secret", 200},
		{"localhost", "http://localhost", "", 403},
		{"localhost", "https://other", "secret", 403},
		{"other", "http://localhost", "secret", 403},
	} {
		r := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/api", strings.NewReader(`{"Op":"list"}`))
		r.Header.Set("Authorization", "Bearer "+tc.key)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		require.Equal(t, tc.status, w.Code)
	}
}

func TestConfiguredCodexPath(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "agterm-codex-hub")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	file := filepath.Join(dir, "codex-path")
	exe, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte(exe+"\n"), 0o600))
	got, err := findCodex(home)
	require.NoError(t, err)
	require.Equal(t, exe, got)
	for _, bad := range []string{"", "./codex", filepath.Join(dir, "missing")} {
		require.NoError(t, os.WriteFile(file, []byte(bad), 0o600))
		_, err = findCodex(home)
		require.Error(t, err)
	}
}
