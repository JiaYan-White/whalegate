// Package desktop opens the gateway's console in a real application window.
//
// The product is a program, not a web page with a launcher: double-clicking the
// executable must produce a window the user recognises as the application, close
// it to quit, and never leave a browser tab behind. Go-webview2 embeds the
// Microsoft Edge WebView2 control (present on Windows 10/11) which gives that
// window without bundling a browser engine.
package desktop

// Options describes the window to open.
type Options struct {
	Title string
	URL   string
	// Width and Height are device-independent pixels. The Windows backend
	// scales them for the monitor DPI and clamps the window to the work area.
	Width  uint
	Height uint
	// OnClose runs once, on the GUI thread, after the window is gone and before
	// Run returns. The caller uses it to stop the servers.
	OnClose func()
}
