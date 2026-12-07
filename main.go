package main

// NWログ取得マクロ（TeraTerm）
// 開発: Yuki Kayamura
// https://github.com/yukkunn611/nwlog-teraterm  (MIT License)
//
// 画面はHTMLで作り、EXE自身のウィンドウに WebView2（Windows標準のEdgeの部品）を埋め込んで表示する。
// 画面からの呼び出しは通信ではなくEXEの中で直接受け取るので、サーバーは立てない。
// 実際のログ取得は従来どおり Tera Term のマクロ(ttpmacro.exe)にやらせる。

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	appName   = "NWログ取得マクロ（TeraTerm）"
	appAuthor = "Yuki Kayamura"
	// 利用規約の版。内容を変えたらここを更新すると、次の起動時にもう一度同意を求める
	termsVersion = "2026-11-18"
)

// リリース時は GitHub Actions が -ldflags "-X main.appVersion=x.y.z" でタグの番号を入れる
var appVersion = "1.4.0"

//go:embed web
var webFS embed.FS

type App struct {
	store   *Store
	runner  *Runner
	token   string
	host    string // 画面の呼び出し先として受け付けるホスト名
	started time.Time
	handler http.Handler // 画面からの呼び出し(/api/...)と画面ファイルの配信

	hubMu     sync.Mutex
	clients   map[chan []byte]struct{} // 開発用のブラウザ表示(Windows以外)で使う
	everConn  bool
	lastEmpty time.Time
	push      func([]byte) // 画面へ進捗を送る（WebView2）
	dirty     chan struct{}
}

func itoa(n int) string { return strconv.Itoa(n) }

// TTLファイルの文字コード。5系はBOM付きUTF-8、4系はShift_JISで書く
func encodeTTL(ttl, ttVersion string) []byte {
	if ttVersion == "4" {
		return toCP932(ttl)
	}
	return append([]byte{0xEF, 0xBB, 0xBF}, []byte(ttl)...)
}

// UTF-8(BOM有無)かShift_JISかを見分けて文字列にする
func decodeText(b []byte) string {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return string(b[3:])
	}
	if utf8.Valid(b) {
		return string(b)
	}
	return fromCP932(b)
}

func main() {
	afterUpdate(os.Args[1:])
	cleanupOld()
	store, err := newStore()
	if err != nil {
		fatalBox("データフォルダを準備できませんでした。\n" + err.Error())
		os.Exit(1)
	}
	app := newApp(store)
	runUI(app) // 画面が閉じられるまで戻らない
	app.runner.Shutdown()
}

func newApp(store *Store) *App {
	tok := make([]byte, 16)
	rand.Read(tok)
	app := &App{
		store:   store,
		token:   hex.EncodeToString(tok),
		started: time.Now(),
		clients: map[chan []byte]struct{}{},
		dirty:   make(chan struct{}, 1),
	}
	app.lastEmpty = time.Now()
	app.runner = newRunner(app.markDirty)
	app.runner.debugRoot = filepath.Join(store.dataDir, "debug")

	sub, _ := fs.Sub(webFS, "web")
	mux := http.NewServeMux()
	app.routes(mux)
	mux.Handle("/", noCache(http.FileServer(http.FS(sub))))
	app.handler = app.guard(mux)
	go app.broadcaster()
	return app
}

func (a *App) setPush(f func([]byte)) {
	a.hubMu.Lock()
	a.push = f
	a.hubMu.Unlock()
}

// 自動更新で新しい版に切り替えるときの終了処理
func (a *App) quit() {
	a.runner.Shutdown()
	os.Exit(0)
}

func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

// 外部サイトから勝手に叩かれないよう、Hostヘッダと合言葉(トークン)を確認する
func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != a.host {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if len(r.URL.Path) >= 5 && r.URL.Path[:5] == "/api/" {
			t := r.Header.Get("X-Token")
			if t == "" {
				t = r.URL.Query().Get("t")
			}
			if t != a.token {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) markDirty() {
	select {
	case a.dirty <- struct{}{}:
	default:
	}
}

// ジョブの状態が変わったら、つながっている画面へまとめて送る
func (a *App) broadcaster() {
	for range a.dirty {
		time.Sleep(120 * time.Millisecond) // 細かい更新を束ねる
		select {
		case <-a.dirty:
		default:
		}
		msg := a.jobJSON()
		a.hubMu.Lock()
		if a.push != nil {
			a.push(msg)
		}
		for ch := range a.clients {
			select {
			case ch <- msg:
			default: // 詰まっている相手は次の更新で追いつく
			}
		}
		a.hubMu.Unlock()
	}
}

func (a *App) jobJSON() []byte {
	b, _ := json.Marshal(a.runner.snapshot())
	return b
}
