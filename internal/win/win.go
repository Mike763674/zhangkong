//go:build windows

// Package win wraps the Win32 pieces the host needs: the virtual display
// driver, display configuration, input injection and window placement.
package win

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	setupapi = windows.NewLazySystemDLL("setupapi.dll")
	newdev   = windows.NewLazySystemDLL("newdev.dll")
	cfgmgr32 = windows.NewLazySystemDLL("cfgmgr32.dll")
	dwmapi   = windows.NewLazySystemDLL("dwmapi.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	pSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	pEnumDisplayDevicesW           = user32.NewProc("EnumDisplayDevicesW")
	pEnumDisplaySettingsW          = user32.NewProc("EnumDisplaySettingsW")
	pChangeDisplaySettingsExW      = user32.NewProc("ChangeDisplaySettingsExW")
	pEnumDisplayMonitors           = user32.NewProc("EnumDisplayMonitors")
	pGetMonitorInfoW               = user32.NewProc("GetMonitorInfoW")
	pGetDisplayConfigBufferSizes   = user32.NewProc("GetDisplayConfigBufferSizes")
	pQueryDisplayConfig            = user32.NewProc("QueryDisplayConfig")
	pDisplayConfigGetDeviceInfo    = user32.NewProc("DisplayConfigGetDeviceInfo")
	pDisplayConfigSetDeviceInfo    = user32.NewProc("DisplayConfigSetDeviceInfo")
	pSetDisplayConfig              = user32.NewProc("SetDisplayConfig")
	pCreateSyntheticPointerDevice  = user32.NewProc("CreateSyntheticPointerDevice")
	pInjectSyntheticPointerInput   = user32.NewProc("InjectSyntheticPointerInput")
	pDestroySyntheticPointerDevice = user32.NewProc("DestroySyntheticPointerDevice")
	pSendInput                     = user32.NewProc("SendInput")
	pMapVirtualKeyW                = user32.NewProc("MapVirtualKeyW")
	pEnumWindows                   = user32.NewProc("EnumWindows")
	pGetWindowTextW                = user32.NewProc("GetWindowTextW")
	pGetWindowTextLengthW          = user32.NewProc("GetWindowTextLengthW")
	pIsWindowVisible               = user32.NewProc("IsWindowVisible")
	pIsWindow                      = user32.NewProc("IsWindow")
	pIsIconic                      = user32.NewProc("IsIconic")
	pGetWindow                     = user32.NewProc("GetWindow")
	pGetWindowLongPtrW             = user32.NewProc("GetWindowLongPtrW")
	pGetClassNameW                 = user32.NewProc("GetClassNameW")
	pGetWindowThreadProcessId      = user32.NewProc("GetWindowThreadProcessId")
	pGetWindowPlacement            = user32.NewProc("GetWindowPlacement")
	pSetWindowPlacement            = user32.NewProc("SetWindowPlacement")
	pSetWindowPos                  = user32.NewProc("SetWindowPos")
	pShowWindow                    = user32.NewProc("ShowWindow")
	pSetForegroundWindow           = user32.NewProc("SetForegroundWindow")
	pGetForegroundWindow           = user32.NewProc("GetForegroundWindow")
	pAttachThreadInput             = user32.NewProc("AttachThreadInput")
	pMonitorFromWindow             = user32.NewProc("MonitorFromWindow")
	pOpenClipboard                 = user32.NewProc("OpenClipboard")
	pCloseClipboard                = user32.NewProc("CloseClipboard")
	pEmptyClipboard                = user32.NewProc("EmptyClipboard")
	pGetClipboardData              = user32.NewProc("GetClipboardData")
	pSetClipboardData              = user32.NewProc("SetClipboardData")

	pGlobalAlloc        = kernel32.NewProc("GlobalAlloc")
	pGlobalLock         = kernel32.NewProc("GlobalLock")
	pGlobalUnlock       = kernel32.NewProc("GlobalUnlock")
	pGlobalSize         = kernel32.NewProc("GlobalSize")
	pGetCurrentThreadId = kernel32.NewProc("GetCurrentThreadId")

	pDwmGetWindowAttribute = dwmapi.NewProc("DwmGetWindowAttribute")

	pSetupDiGetINFClassW               = setupapi.NewProc("SetupDiGetINFClassW")
	pSetupDiCreateDeviceInfoList       = setupapi.NewProc("SetupDiCreateDeviceInfoList")
	pSetupDiCreateDeviceInfoW          = setupapi.NewProc("SetupDiCreateDeviceInfoW")
	pSetupDiSetDeviceRegistryPropertyW = setupapi.NewProc("SetupDiSetDeviceRegistryPropertyW")
	pSetupDiGetDeviceRegistryPropertyW = setupapi.NewProc("SetupDiGetDeviceRegistryPropertyW")
	pSetupDiCallClassInstaller         = setupapi.NewProc("SetupDiCallClassInstaller")
	pSetupDiDestroyDeviceInfoList      = setupapi.NewProc("SetupDiDestroyDeviceInfoList")
	pSetupDiGetClassDevsW              = setupapi.NewProc("SetupDiGetClassDevsW")
	pSetupDiEnumDeviceInfo             = setupapi.NewProc("SetupDiEnumDeviceInfo")
	pSetupDiGetDeviceInstanceIdW       = setupapi.NewProc("SetupDiGetDeviceInstanceIdW")
	pSetupDiRemoveDevice               = setupapi.NewProc("SetupDiRemoveDevice")

	pUpdateDriverForPlugAndPlayDevicesW = newdev.NewProc("UpdateDriverForPlugAndPlayDevicesW")

	pCMLocateDevNodeW   = cfgmgr32.NewProc("CM_Locate_DevNodeW")
	pCMEnableDevNode    = cfgmgr32.NewProc("CM_Enable_DevNode")
	pCMDisableDevNode   = cfgmgr32.NewProc("CM_Disable_DevNode")
	pCMGetDevNodeStatus = cfgmgr32.NewProc("CM_Get_DevNode_Status")
)

// SetDPIAware makes the process per-monitor DPI aware (v2) so every
// coordinate it sees and sends is in physical pixels.
func SetDPIAware() {
	const perMonitorAwareV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
	pSetProcessDpiAwarenessContext.Call(perMonitorAwareV2)
}

type RECT struct{ Left, Top, Right, Bottom int32 }

func (r RECT) W() int32 { return r.Right - r.Left }
func (r RECT) H() int32 { return r.Bottom - r.Top }

type POINT struct{ X, Y int32 }

func utf16z(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func str16(b []uint16) string { return windows.UTF16ToString(b) }

func lastErr(e error) error {
	if errno, ok := e.(syscall.Errno); ok && errno == 0 {
		return syscall.EINVAL
	}
	return e
}

var _ = unsafe.Sizeof(0)
