package desktop

import (
	"errors"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

// OPENFILENAMEW for the system single-file picker.
type openFileName struct {
	size                           uint32
	owner, instance                uintptr
	filter, customFilter           *uint16
	maxFilter, index               uint32
	file                           *uint16
	maxFile                        uint32
	fileTitle                      *uint16
	maxTitle                       uint32
	initialDir, title              *uint16
	flags                          uint32
	offset, extension              uint16
	defaultExt                     *uint16
	data, hook, template, reserved uintptr
	reservedFlags, flagsEx         uint32
}

func PickVideo(extensions string) (string, error) {
	dialog := syscall.NewLazyDLL("comdlg32.dll")
	filter := utf16.Encode([]rune("视频文件\x00*." + strings.ReplaceAll(extensions, " ", ";*.") + "\x00\x00"))
	file := make([]uint16, 32768)
	var options openFileName
	options.size = uint32(unsafe.Sizeof(options))
	options.owner = shellHwnd()
	options.filter = &filter[0]
	options.file = &file[0]
	options.maxFile = uint32(len(file))
	options.flags = 0x00001000 | 0x00000800 | 0x00000008 | 0x00080000 // file/path must exist, keep CWD, Explorer UI
	ok, _, _ := dialog.NewProc("GetOpenFileNameW").Call(uintptr(unsafe.Pointer(&options)))
	if ok == 0 {
		if code, _, _ := dialog.NewProc("CommDlgExtendedError").Call(); code != 0 {
			return "", errors.New("无法打开文件选择器，请输入完整路径")
		}
		return "", nil
	}
	return syscall.UTF16ToString(file), nil
}
