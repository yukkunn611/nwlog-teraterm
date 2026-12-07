//go:build !windows

package main

// Windows以外（開発機での動作テスト用）。127.0.0.1 で待ち受けて、ブラウザで画面を開いてもらう。
// Windows版はEXEのウィンドウに画面を埋め込むので、この仕組みは使わない（ui_windows.go）。

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

func runUI(app *App) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fatalBox("起動できませんでした。\n" + err.Error())
		os.Exit(1)
	}
	app.host = ln.Addr().String()
	app.routeEvents()
	go http.Serve(ln, app.handler)

	url := fmt.Sprintf("http://%s/?t=%s", app.host, app.token)
	fmt.Println(url)

	// 画面が閉じられたら終了する
	for {
		time.Sleep(500 * time.Millisecond)
		app.hubMu.Lock()
		n := len(app.clients)
		ever := app.everConn
		idle := time.Since(app.lastEmpty)
		app.hubMu.Unlock()
		if n > 0 {
			continue
		}
		if ever && idle > 6*time.Second {
			break
		}
		if !ever && time.Since(app.started) > 120*time.Second {
			break
		}
	}
}

// 進捗をブラウザへ流し続ける（Server-Sent Events）
func (a *App) routeEvents() {
	inner := a.handler
	a.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/events" && r.Host == a.host && r.URL.Query().Get("t") == a.token {
			a.handleEvents(w, r)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "stream unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ch := make(chan []byte, 8)
	a.hubMu.Lock()
	a.clients[ch] = struct{}{}
	a.everConn = true
	a.hubMu.Unlock()
	defer func() {
		a.hubMu.Lock()
		delete(a.clients, ch)
		if len(a.clients) == 0 {
			a.lastEmpty = time.Now()
		}
		a.hubMu.Unlock()
	}()

	fmt.Fprintf(w, "data: %s\n\n", a.jobJSON())
	fl.Flush()
	keep := time.NewTicker(15 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", msg)
			fl.Flush()
		case <-keep.C:
			fmt.Fprint(w, ": keep\n\n")
			fl.Flush()
		}
	}
}

func pickSaveFile(title, defName string) (string, error) { return "", nil }
