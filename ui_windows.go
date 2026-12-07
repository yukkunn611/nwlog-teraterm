//go:build windows

package main

// アプリの画面。EXE自身のウィンドウを作り、その中に WebView2（Edgeの表示部品）を埋め込む。
//
// v1.3まではEXEが 127.0.0.1 で待ち受けるサーバーになり、Edgeのアプリウィンドウがそこへ接続していた。
// その方式だと、最小化やスリープ復帰でEdgeが画面を一時停止させたときにつながりが切れ、
// 「画面が閉じられた」と判断してEXEが終了 → 画面だけ残って「Failed to fetch」になることがあった。
// いまは画面からの呼び出し(/api/...)を WebView2 の中で横取りしてEXEの中で直接処理するので、
// 通信もサーバーも無く、ウィンドウを閉じない限り終了しない。

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"nwlog/internal/webview2/edge"
	"nwlog/internal/webview2/webviewloader"
)

const (
	uiHost       = "nwlog.localhost" // 画面の仮のアドレス。実際の通信は発生しない
	wmDispatch   = 0x8000 + 1        // WM_APP+1: ほかのスレッドから頼まれた処理をUIスレッドで実行する
	webview2Page = "https://developer.microsoft.com/microsoft-edge/webview2/"
)

var (
	kernel32ui = syscall.NewLazyDLL("kernel32.dll")
	user32ui   = syscall.NewLazyDLL("user32.dll")

	pCreateMutexW          = kernel32ui.NewProc("CreateMutexW")
	pGetModuleHandleW      = kernel32ui.NewProc("GetModuleHandleW")
	pRegisterClassExW      = user32ui.NewProc("RegisterClassExW")
	pCreateWindowExW       = user32ui.NewProc("CreateWindowExW")
	pDefWindowProcW        = user32ui.NewProc("DefWindowProcW")
	pDestroyWindow         = user32ui.NewProc("DestroyWindow")
	pShowWindow            = user32ui.NewProc("ShowWindow")
	pUpdateWindow          = user32ui.NewProc("UpdateWindow")
	pGetMessageW           = user32ui.NewProc("GetMessageW")
	pTranslateMessage      = user32ui.NewProc("TranslateMessage")
	pDispatchMessageW      = user32ui.NewProc("DispatchMessageW")
	pPostMessageW          = user32ui.NewProc("PostMessageW")
	pPostQuitMessage       = user32ui.NewProc("PostQuitMessage")
	pLoadIconW             = user32ui.NewProc("LoadIconW")
	pLoadCursorW           = user32ui.NewProc("LoadCursorW")
	pFindWindowW           = user32ui.NewProc("FindWindowW")
	pSetForegroundWindow   = user32ui.NewProc("SetForegroundWindow")
	pIsIconicUI            = user32ui.NewProc("IsIconic")
	pSetWindowPos          = user32ui.NewProc("SetWindowPos")
	pGetWindowPlacement    = user32ui.NewProc("GetWindowPlacement")
	pSetWindowPlacement    = user32ui.NewProc("SetWindowPlacement")
	pMonitorFromRect       = user32ui.NewProc("MonitorFromRect")
	pGetDpiForWindow       = user32ui.NewProc("GetDpiForWindow")
	pGetDpiForSystem       = user32ui.NewProc("GetDpiForSystem")
	pSystemParametersInfoW = user32ui.NewProc("SystemParametersInfoW")
	pMessageBoxWUI         = user32ui.NewProc("MessageBoxW")
)

// ダイアログの親にするアプリのウィンドウ（sys_windows.go の dialogOwner から使う）
var mainHwnd uintptr

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
}

type winRect struct{ Left, Top, Right, Bottom int32 }

type winPlacement struct {
	length           uint32
	flags            uint32
	showCmd          uint32
	ptMinPosition    struct{ x, y int32 }
	ptMaxPosition    struct{ x, y int32 }
	rcNormalPosition winRect
}

type winUI struct {
	app   *App
	hwnd  uintptr
	wv    *edge.Chromium
	ready bool

	mu    sync.Mutex
	queue []func()

	placePath string
}

var theUI *winUI

func runUI(app *App) {
	// 二重起動なら、すでに開いているウィンドウを手前に出して終わる
	sum := sha1.Sum([]byte(strings.ToLower(app.store.dataDir)))
	key := hex.EncodeToString(sum[:])[:12]
	className := "NWLogTeraTerm_" + key
	_, _, merr := pCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(u16ptr("Local\\NWLogTeraTerm_"+key))))
	if merr == syscall.ERROR_ALREADY_EXISTS {
		for i := 0; i < 20; i++ { // 前のウィンドウがまだ作られている途中のこともあるので少し待つ
			if h, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(u16ptr(className))), 0); h != 0 {
				if r, _, _ := pIsIconicUI.Call(h); r != 0 {
					pShowWindow.Call(h, 9) // SW_RESTORE
				}
				pSetForegroundWindow.Call(h)
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		return
	}

	// WebView2ランタイム（Windows 10/11には標準で入っている）が無ければ案内して終わる
	if ver, err := webviewloader.GetAvailableCoreWebView2BrowserVersionString(""); err != nil || ver == "" {
		msg := "このアプリの画面の表示には「Microsoft Edge WebView2 ランタイム」が必要ですが、このPCには入っていません。\n\n" +
			"Microsoftのサイトから「Evergreen Bootstrapper」または「Evergreen Standalone Installer」を入手してインストールしてから、もう一度起動してください。\n\n" +
			"ダウンロードページを開きますか？"
		r, _, _ := pMessageBoxWUI.Call(0, uintptr(unsafe.Pointer(u16ptr(msg))), uintptr(unsafe.Pointer(u16ptr(appName))), 0x04|0x30) // YESNO|ICONWARNING
		if r == 6 {                                                                                                                  // IDYES
			openPath(webview2Page)
		}
		return
	}

	// v1.3まで画面に使っていたEdgeの専用プロファイルはもう要らない
	if base := os.Getenv("LocalAppData"); base != "" {
		go os.RemoveAll(filepath.Join(base, "NWLogTT", "ui"))
	}
	os.Remove(filepath.Join(app.store.dataDir, "instance.json"))

	app.host = uiHost
	u := &winUI{app: app, placePath: filepath.Join(app.store.dataDir, "window.json")}
	theUI = u
	if err := u.createWindow(className); err != nil {
		fatalBox("画面を作成できませんでした。\n" + err.Error())
		return
	}

	wv := edge.NewChromium()
	u.wv = wv
	// 画面の部品が使う作業フォルダ（キャッシュなど）。EXEの横を汚さないようデータフォルダの中に置く
	wv.DataPath = filepath.Join(app.store.dataDir, "webview2")
	wv.SetErrorCallback(func(err error) {
		u.logError(err)
		if !u.ready {
			fatalBox("画面の部品(WebView2)を起動できませんでした。\n" + err.Error())
		}
	})
	wv.WebResourceRequestedCallback = u.onRequest
	wv.MessageCallback = func(string, *edge.ICoreWebView2, *edge.ICoreWebView2WebMessageReceivedEventArgs) {}
	pageURL := fmt.Sprintf("http://%s/?t=%s", uiHost, app.token)
	// 画面の描画を担当する子プロセスが落ちたら、記録して画面を読み込み直す（取得中の処理はEXE側で続いている）
	wv.ProcessFailedCallback = func(_ *edge.ICoreWebView2, _ *edge.ICoreWebView2ProcessFailedEventArgs) {
		u.logError(fmt.Errorf("WebView2のプロセスが異常終了しました。画面を読み込み直します"))
		u.dispatch(func() { wv.Navigate(pageURL) })
	}
	wv.Embed(u.hwnd) // 準備ができるまでここで待つ（その間もウィンドウのメッセージは処理される）

	debug := app.store.loadSettings().Debug
	if s, err := wv.GetSettings(); err == nil {
		s.PutAreDevToolsEnabled(debug) // デバッグモードのときだけ F12 で開発者ツールを出せる
		s.PutIsStatusBarEnabled(false)
		s.PutIsBuiltInErrorPageEnabled(true)
	}
	// パスワード欄があるので、入力内容の保存や候補表示はさせない
	wv.PutIsGeneralAutofillEnabled(false)
	wv.PutIsPasswordAutosaveEnabled(false)
	// 高DPI画面やモニタをまたいだときに文字の大きさを合わせる
	if c3 := wv.GetController().GetICoreWebView2Controller3(); c3 != nil {
		c3.PutShouldDetectMonitorScaleChanges(true)
	}
	wv.SetBackgroundColour(0xee, 0xf1, 0xf5, 0xff) // 画面の地の色。読み込み中に白く光らないように
	wv.AddWebResourceRequestedFilter("http://"+uiHost+"/*", edge.COREWEBVIEW2_WEB_RESOURCE_CONTEXT_ALL)
	u.ready = true
	wv.Resize()
	mainHwnd = u.hwnd

	// 取得状況が変わったら画面へ送る（送るのはUIスレッドの仕事なので頼む形にする）
	app.setPush(func(msg []byte) {
		s := string(msg)
		u.dispatch(func() { wv.PostWebMessage(s) })
	})
	wv.Navigate(pageURL)
	wv.Focus()

	var m winMsg
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	app.setPush(nil)
	wv.ShuttingDown()
}

func (u *winUI) createWindow(className string) error {
	hinst, _, _ := pGetModuleHandleW.Call(0)
	icon, _, _ := pLoadIconW.Call(hinst, uintptr(unsafe.Pointer(u16ptr("APP")))) // winres で埋め込んだアイコン
	cursor, _, _ := pLoadCursorW.Call(0, 32512)                                  // IDC_ARROW
	wc := wndClassEx{
		style:         0x0002 | 0x0001, // CS_HREDRAW | CS_VREDRAW
		lpfnWndProc:   syscall.NewCallback(u.wndProc),
		hInstance:     hinst,
		hIcon:         icon,
		hIconSm:       icon,
		hCursor:       cursor,
		hbrBackground: 5 + 1, // COLOR_WINDOW+1
		lpszClassName: u16ptr(className),
	}
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	if r, _, err := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return err
	}

	// 初期サイズ。前回の位置が残っていればあとで戻す
	dpi := systemDPI()
	w, h := scale(1600, dpi), scale(960, dpi)
	var work winRect
	pSystemParametersInfoW.Call(0x0030, 0, uintptr(unsafe.Pointer(&work)), 0) // SPI_GETWORKAREA
	if ww := work.Right - work.Left; ww > 0 && int32(w) > ww {
		w = int(ww)
	}
	if wh := work.Bottom - work.Top; wh > 0 && int32(h) > wh {
		h = int(wh)
	}
	x := int(work.Left) + (int(work.Right-work.Left)-w)/2
	y := int(work.Top) + (int(work.Bottom-work.Top)-h)/2

	title := fmt.Sprintf("%s  v%s", appName, appVersion)
	hwnd, _, err := pCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(u16ptr(className))),
		uintptr(unsafe.Pointer(u16ptr(title))),
		0x00CF0000, // WS_OVERLAPPEDWINDOW
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		0, 0, hinst, 0,
	)
	if hwnd == 0 {
		return err
	}
	u.hwnd = hwnd

	show := uintptr(5) // SW_SHOW
	if cmd, ok := u.restorePlacement(); ok {
		show = cmd // 前回最大化していたら最大化で出す
	}
	pShowWindow.Call(hwnd, show)
	pUpdateWindow.Call(hwnd)
	return nil
}

func (u *winUI) wndProc(hwnd, msg, wp, lp uintptr) uintptr {
	switch msg {
	case 0x0005: // WM_SIZE
		if u.ready {
			if wp == 1 { // SIZE_MINIMIZED: 見えない間は描画を止めて軽くする
				u.wv.Hide()
			} else {
				u.wv.Show()
				u.wv.Resize()
			}
		}
		return 0
	case 0x0003, 0x0216: // WM_MOVE, WM_MOVING
		if u.ready {
			u.wv.NotifyParentWindowPositionChanged()
		}
	case 0x0007: // WM_SETFOCUS
		if u.ready {
			u.wv.Focus()
		}
		return 0
	case 0x0024: // WM_GETMINMAXINFO: これより小さくすると表が崩れる
		dpi := windowDPI(hwnd)
		mmi := (*[10]int32)(unsafe.Pointer(lp))
		mmi[6], mmi[7] = int32(scale(960, dpi)), int32(scale(600, dpi)) // ptMinTrackSize
		return 0
	case 0x02E0: // WM_DPICHANGED: 移動先のモニタに合わせた大きさにする
		r := (*winRect)(unsafe.Pointer(lp))
		pSetWindowPos.Call(hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), 0x0004|0x0010) // NOZORDER|NOACTIVATE
		return 0
	case 0x0010: // WM_CLOSE
		if u.app.runner.isRunning() {
			q := "ログを取得中です。\n中断して終了しますか？（実行中のTera Termも閉じます）"
			r, _, _ := pMessageBoxWUI.Call(hwnd, uintptr(unsafe.Pointer(u16ptr(q))), uintptr(unsafe.Pointer(u16ptr(appName))), 0x04|0x30|0x100) // YESNO|ICONWARNING|DEFBUTTON2
			if r != 6 {
				return 0
			}
		}
		u.savePlacement()
		pDestroyWindow.Call(hwnd)
		return 0
	case 0x0002: // WM_DESTROY
		pPostQuitMessage.Call(0)
		return 0
	case wmDispatch:
		u.mu.Lock()
		q := u.queue
		u.queue = nil
		u.mu.Unlock()
		for _, f := range q {
			f()
		}
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

// ほかのスレッドから、UIスレッドで実行してほしい処理を積む
func (u *winUI) dispatch(f func()) {
	u.mu.Lock()
	u.queue = append(u.queue, f)
	n := len(u.queue)
	u.mu.Unlock()
	if n == 1 {
		pPostMessageW.Call(u.hwnd, wmDispatch, 0, 0)
	}
}

// 画面からの読み込み・呼び出しを横取りして、EXEの中で処理した結果を返す。
// 処理（Tera Termの起動やダイアログ表示など）に時間がかかっても画面が固まらないよう、
// 返事を「保留」にして別のスレッドで処理し、できあがったらUIスレッドに戻って返す。
func (u *winUI) onRequest(req *edge.ICoreWebView2WebResourceRequest, args *edge.ICoreWebView2WebResourceRequestedEventArgs) {
	uri, err := req.GetUri()
	if err != nil {
		return
	}
	method, _ := req.GetMethod()
	if method == "" {
		method = "GET"
	}
	hdr := http.Header{}
	if h, err := req.GetHeaders(); err == nil && h != nil {
		if it, err := h.GetIterator(); err == nil && it != nil {
			for {
				ok, err := it.HasCurrentHeader()
				if err != nil || !ok {
					break
				}
				if k, v, err := it.GetCurrentHeader(); err == nil {
					hdr.Add(k, v)
				}
				if more, err := it.MoveNext(); err != nil || !more {
					break
				}
			}
			it.Release()
		}
		h.Release()
	}
	var body []byte
	if st, err := req.GetContent(); err == nil && st != nil {
		buf := make([]byte, 64*1024)
		for {
			n, err := st.Read(buf)
			body = append(body, buf[:n]...)
			if err != nil || n == 0 {
				break
			}
		}
		st.Release()
	}

	deferral, err := args.GetDeferral()
	if err != nil {
		return // 保留できなければ横取りしない（画面側には通信エラーとして見える）
	}
	args.AddRef()
	go func() {
		rec := newRecorder()
		r, err := http.NewRequest(method, uri, bytes.NewReader(body))
		if err != nil {
			rec.WriteHeader(400)
		} else {
			r.Host = uiHost
			r.Header = hdr
			func() {
				defer func() {
					if p := recover(); p != nil {
						u.logError(fmt.Errorf("%s %s: %v", method, r.URL.Path, p))
						rec.reset(500)
					}
				}()
				u.app.handler.ServeHTTP(rec, r)
			}()
		}
		u.dispatch(func() {
			defer func() {
				deferral.Complete()
				deferral.Release()
				args.Release()
			}()
			var hs strings.Builder
			for k, vs := range rec.h {
				for _, v := range vs {
					hs.WriteString(k + ": " + v + "\r\n")
				}
			}
			resp, err := u.wv.Environment().CreateWebResourceResponse(rec.buf.Bytes(), rec.code, http.StatusText(rec.code), hs.String())
			if err != nil {
				u.logError(err)
				return
			}
			args.PutResponse(resp)
			resp.Release()
		})
	}()
}

// http.ResponseWriter の最小限の代わり（結果をため込むだけ）
type recorder struct {
	h    http.Header
	code int
	buf  bytes.Buffer
	sent bool
}

func newRecorder() *recorder { return &recorder{h: http.Header{}, code: 200} }

func (r *recorder) Header() http.Header { return r.h }
func (r *recorder) WriteHeader(code int) {
	if !r.sent {
		r.code, r.sent = code, true
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	r.sent = true
	return r.buf.Write(b)
}
func (r *recorder) reset(code int) {
	r.h = http.Header{"Content-Type": {"text/plain; charset=utf-8"}}
	r.buf.Reset()
	r.code = code
}

// 画面まわりのエラーは data\ui_error.log に残す（調査用）
func (u *winUI) logError(err error) {
	if err == nil {
		return
	}
	f, e := os.OpenFile(filepath.Join(u.app.store.dataDir, "ui_error.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if e != nil {
		return
	}
	defer f.Close()
	if fi, _ := f.Stat(); fi != nil && fi.Size() > 1<<20 {
		f.Truncate(0)
	}
	fmt.Fprintf(f, "%s v%s %v\r\n", time.Now().Format("2006-01-02 15:04:05"), appVersion, err)
}

// ---- ウィンドウの位置と大きさを覚えておく ----

type savedPlace struct {
	X, Y, W, H int32
	Max        bool
}

func (u *winUI) savePlacement() {
	var wp winPlacement
	wp.length = uint32(unsafe.Sizeof(wp))
	if r, _, _ := pGetWindowPlacement.Call(u.hwnd, uintptr(unsafe.Pointer(&wp))); r == 0 {
		return
	}
	rc := wp.rcNormalPosition
	b, _ := json.Marshal(savedPlace{X: rc.Left, Y: rc.Top, W: rc.Right - rc.Left, H: rc.Bottom - rc.Top, Max: wp.showCmd == 3})
	os.WriteFile(u.placePath, b, 0o644)
}

// 前回の位置に戻す。戻せたら表示のしかた(SW_SHOWNORMAL / SW_SHOWMAXIMIZED)を返す
func (u *winUI) restorePlacement() (uintptr, bool) {
	b, err := os.ReadFile(u.placePath)
	if err != nil {
		return 0, false
	}
	var sp savedPlace
	if json.Unmarshal(b, &sp) != nil || sp.W < 200 || sp.H < 150 {
		return 0, false
	}
	rc := winRect{sp.X, sp.Y, sp.X + sp.W, sp.Y + sp.H}
	// モニタ構成が変わって画面外になる位置なら使わない
	if m, _, _ := pMonitorFromRect.Call(uintptr(unsafe.Pointer(&rc)), 0); m == 0 { // MONITOR_DEFAULTTONULL
		return 0, false
	}
	// ここではまだ表示しない（showCmd=SW_HIDE）。位置だけ入れておき、表示は呼び出し側で行う
	wp := winPlacement{showCmd: 0, rcNormalPosition: rc}
	wp.length = uint32(unsafe.Sizeof(wp))
	if r, _, _ := pSetWindowPlacement.Call(u.hwnd, uintptr(unsafe.Pointer(&wp))); r == 0 {
		return 0, false
	}
	if sp.Max {
		return 3, true
	}
	return 1, true
}

func systemDPI() int {
	if pGetDpiForSystem.Find() == nil {
		if d, _, _ := pGetDpiForSystem.Call(); d > 0 {
			return int(d)
		}
	}
	return 96
}

func windowDPI(hwnd uintptr) int {
	if pGetDpiForWindow.Find() == nil {
		if d, _, _ := pGetDpiForWindow.Call(hwnd); d > 0 {
			return int(d)
		}
	}
	return systemDPI()
}

func scale(v, dpi int) int { return v * dpi / 96 }
