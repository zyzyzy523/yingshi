//go:build darwin

// Package desktop opens the application in a native system WebView window
// instead of shipping a bundled browser runtime.
package desktop

/*
#cgo darwin LDFLAGS: -framework Cocoa -framework WebKit
#include <stdlib.h>
void RunDesktopWindow(const char* url);
void QuitDesktopApp(void);
char* PickVideoFile(const char* extensions);
*/
import "C"

import (
	"runtime"
	"unsafe"
)

func init() {
	// Cocoa windows must be created and run on the process main thread.
	runtime.LockOSThread()
}

// Run shows the address in a native WKWebView window and blocks until the
// window is closed.
func Run(address string) {
	value := C.CString(address)
	defer C.free(unsafe.Pointer(value))
	C.RunDesktopWindow(value)
}

// Quit asks the native application to terminate on the main thread.
func Quit() { C.QuitDesktopApp() }

func PickVideo(extensions string) (string, error) {
	types := C.CString(extensions)
	defer C.free(unsafe.Pointer(types))
	path := C.PickVideoFile(types)
	if path == nil {
		return "", nil
	}
	defer C.free(unsafe.Pointer(path))
	return C.GoString(path), nil
}
