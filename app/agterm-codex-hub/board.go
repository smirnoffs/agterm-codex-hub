package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/umputun/agterm-hub/app/agterm"
	"github.com/umputun/agterm-hub/app/forge"
	"github.com/umputun/agterm-hub/app/forge/program"
)

//go:embed index.html
var page []byte

func token() string { return rand.Text() }

func (h *hub) board(ctx context.Context) error {
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("local dashboard: %w", err)
	}
	host, key := listener.Addr().String(), token()
	srv := &http.Server{Handler: h.handler(host, key), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 4 * time.Minute, IdleTimeout: 30 * time.Second}
	defer func() { _ = srv.Close() }()
	ended := make(chan error, 1)
	go func() { ended <- srv.Serve(listener) }()
	_, err = h.client.OpenOverlay(ctx, agterm.Overlay{Window: h.window, Session: h.session, Pane: os.Getenv("AGTERM_PANE"), URL: "http://" + host + "/#" + key, JavaScript: true})
	if err != nil {
		return fmt.Errorf("show dashboard: %w", err)
	}
	fmt.Println("Codex Hub · Ctrl+C stops the dashboard. Running tasks keep their own sessions.")
	select {
	case <-ctx.Done():
		return nil
	case err = <-ended:
		return fmt.Errorf("dashboard server: %w", err)
	}
}

type action struct {
	Op, Message, Request string
	ID                   int64
}

func (h *hub) handler(host, key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.Host != host {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(page)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("Origin") != "http://"+host {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		var a action
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536)).Decode(&a) != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		result, err := h.act(r.Context(), a)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
}

func (h *hub) act(ctx context.Context, a action) (any, error) {
	switch a.Op {
	case "list":
		if err := h.recoverLost(ctx); err != nil {
			return nil, err
		}
		rows, err := h.list(ctx, a.ID)
		return struct {
			Project string
			Rows    []turn
		}{h.project, rows}, err
	case "send":
		if err := h.dispatch(ctx, a.ID, a.Message, a.Request); err != nil {
			return nil, err
		}
		var id int64
		if err := h.GetContext(ctx, &id, "SELECT task FROM turns WHERE request=? AND window=? AND project=?", a.Request, h.window, h.project); err != nil {
			return nil, fmt.Errorf("read new task: %w", err)
		}
		return id, nil
	case "stop":
		return nil, h.stop(ctx, a.ID)
	case "assess":
		return h.assess(ctx, a.ID)
	case "route":
		return h.route(ctx, a.Message)
	case "focus":
		var session string
		if err := h.GetContext(ctx, &session, "SELECT session FROM turns WHERE project=? AND window=? AND id=? AND state='running'", h.project, h.window, a.ID); err != nil {
			return nil, errors.New("session is no longer active")
		}
		if err := h.client.SelectSession(ctx, h.window, session); err != nil {
			return nil, fmt.Errorf("show session: %w", err)
		}
		return true, nil
	default:
		return nil, errors.New("unknown action")
	}
}

func (h *hub) route(ctx context.Context, message string) (forge.Route, error) {
	rows, err := h.list(ctx, 0)
	if err != nil {
		return forge.Route{}, err
	}
	var choices []forge.Candidate
	for _, t := range rows {
		if t.Thread == "" || t.State == "running" || t.State == "starting" || t.State == "stopping" {
			continue
		}
		p, r := []rune(t.Prompt), []rune(t.Reply)
		choices = append(choices, forge.Candidate{ID: t.Task, Title: string(p[:min(len(p), 240)]), LastReply: string(r[max(0, len(r)-400):])})
		if len(choices) == 20 {
			break
		}
	}
	route, err := forge.Recommend(ctx, program.Exec{}, h.codex, message, choices)
	if err != nil {
		return forge.Route{}, fmt.Errorf("route message: %w", err)
	}
	return route, nil
}

func (h *hub) assess(ctx context.Context, id int64) (forge.Route, error) {
	if id <= 0 {
		return forge.Route{}, errChanged
	}
	rows, err := h.list(ctx, id)
	if err != nil {
		return forge.Route{}, err
	}
	if len(rows) == 0 {
		return forge.Route{}, errChanged
	}
	latest := rows[0]
	first, p, r := []rune(rows[len(rows)-1].Prompt), []rune(latest.Prompt), []rune(latest.Reply)
	task := forge.Candidate{ID: id, Title: string(first[:min(len(first), 1500)]) + "\nLatest request: " + string(p[:min(len(p), 1500)]), LastReply: latest.State + " " + latest.Activity + "\n" + string(r[max(0, len(r)-5000):])}
	result, err := forge.Assess(ctx, program.Exec{}, h.codex, task)
	if err != nil {
		return forge.Route{}, fmt.Errorf("assess task: %w", err)
	}
	return result, nil
}
