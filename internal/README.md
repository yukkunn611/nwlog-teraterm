# internal

外部のライブラリを、ネットにつながらない環境でもビルドできるようにリポジトリへ取り込んだものです。

| フォルダ | 元 | ライセンス |
|---|---|---|
| `webview2/` | [wailsapp/go-webview2](https://github.com/wailsapp/go-webview2) (commit e08e939) の `pkg/edge` `pkg/combridge` `webviewloader` `internal/w32` | MIT（`webview2/LICENSE`） |
| `xsys/` | [golang.org/x/sys](https://github.com/golang/sys) v0.27.0 の `windows` `windows/registry` | BSD-3-Clause（`xsys/LICENSE`） |

変更点
- import パスを `nwlog/internal/...` に書き換え
- テスト・コード生成用ファイル、WebView2Loader.dll を使う版（`native_webview2loader` タグ用）を削除。DLLをメモリから読み込む処理は入っていません
- `edge/corewebview2.go` `CreateWebResourceResponse` で本文が空になる不具合を修正
- `edge/chromium.go` 画面の初期化後はエラーで強制終了しないように変更、`PostWebMessage` `WebView` を追加
