//go:build windows

package smtc

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"Metabox-Nexus-PlayerCap/i18n"

	ole "github.com/go-ole/go-ole"
)

// IID 与 vtable 次序出自 Windows SDK 10.0.26100.0 的 winrt\windows.media.control.h / .idl 与 winrt\asyncinfo.h。
// 各接口都继承 IInspectable：0 QueryInterface、1 AddRef、2 Release、3 GetIids、4 GetRuntimeClassName、5 GetTrustLevel，
// 自有方法从 6 起。
var (
	// IGlobalSystemMediaTransportControlsSessionManagerStatics：6 RequestAsync。
	iidManagerStatics = ole.NewGUID("{2050C4EE-11A0-57DE-AED7-C97C70338245}")
	// IAsyncInfo：6 get_Id、7 get_Status、8 get_ErrorCode、9 Cancel、10 Close。
	iidAsyncInfo = ole.NewGUID("{00000036-0000-0000-C000-000000000046}")
)

const (
	managerClass = "Windows.Media.Control.GlobalSystemMediaTransportControlsSessionManager"

	vtRequestAsync = 6 // ManagerStatics.RequestAsync
	// IAsyncOperation<GlobalSystemMediaTransportControlsSessionManager>（IID 3eec115e-7346-5c27-8c5f-da78514a277b）：
	// 6 put_Completed、7 get_Completed、8 GetResults。
	vtGetResults     = 8
	vtAsyncStatus    = 7 // IAsyncInfo.get_Status
	vtAsyncErrorCode = 8 // IAsyncInfo.get_ErrorCode
	vtAsyncCancel    = 9 // IAsyncInfo.Cancel
	// IGlobalSystemMediaTransportControlsSessionManager（CACE8EAC-E86E-504A-AB31-5FF8FF1BCE49）：
	// 6 GetCurrentSession（不用）、7 GetSessions。
	vtGetSessions = 7
	// IVectorView<GlobalSystemMediaTransportControlsSession>（9b2672da-5088-5a1d-acd9-a3fc5ef1cfa4）：6 GetAt、7 get_Size。
	vtGetAt   = 6
	vtGetSize = 7
	// IGlobalSystemMediaTransportControlsSession（7148C835-9B14-5AE2-AB85-DC9B1C14E1A8）：6 get_SourceAppUserModelId、
	// 7 TryGetMediaPropertiesAsync、8 GetTimelineProperties、9 GetPlaybackInfo。
	vtSourceAppUserModelID = 6
	vtGetPlaybackInfo      = 9
	// IGlobalSystemMediaTransportControlsSessionPlaybackInfo（94B4B6CF-E8BA-51AD-87A7-C10ADE106127）：
	// 6 get_Controls、7 get_PlaybackStatus。
	vtPlaybackStatus = 7
)

// AsyncStatus（asyncinfo.h）。
const (
	asyncStarted   = 0
	asyncCompleted = 1
)

var errAsyncIncomplete = i18n.Sentinel("the asynchronous request did not complete")

const (
	sFalse          = 0x00000001
	asyncPoll       = 10 * time.Millisecond
	asyncGiveUpTime = 10 * time.Second // 调用方 2 s 不等之后，本调用至多再查这么久即放弃，不常驻
)

// ReadPlaybackStatus 在调用它的 goroutine 上（锁定 OS 线程、多线程套间）读 AUMID 为 aumid 的会话的播放状态。
// 会阻塞到 WinRT 的异步请求完成，至多约 10 s；调用方自行限时（设计 3.7.2：整次至多 2 s，超时不等）。
func ReadPlaybackStatus(aumid string) (Status, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := ole.RoInitialize(1); err != nil { // RO_INIT_MULTITHREADED
		var oe *ole.OleError
		if !errors.As(err, &oe) || oe.Code() != sFalse {
			return 0, interfaceErr("RoInitialize", err)
		}
	}
	defer ole.CoUninitialize() // 与成功的 RoInitialize（含 S_FALSE）配对
	statics, err := ole.RoGetActivationFactory(managerClass, iidManagerStatics)
	if err != nil {
		return 0, interfaceErr("RoGetActivationFactory", err)
	}
	staticsPtr := unsafe.Pointer(statics)
	defer release(staticsPtr)

	var op unsafe.Pointer
	if hr := call(staticsPtr, vtRequestAsync, uintptr(unsafe.Pointer(&op))); failed(hr) || op == nil {
		return 0, interfaceErr("RequestAsync", hrErr(hr))
	}
	defer release(op)
	if err := waitAsync(op); err != nil {
		return 0, err
	}
	var manager unsafe.Pointer
	if hr := call(op, vtGetResults, uintptr(unsafe.Pointer(&manager))); failed(hr) || manager == nil {
		return 0, interfaceErr("GetResults", hrErr(hr))
	}
	defer release(manager)

	var sessions unsafe.Pointer
	if hr := call(manager, vtGetSessions, uintptr(unsafe.Pointer(&sessions))); failed(hr) || sessions == nil {
		return 0, interfaceErr("GetSessions", hrErr(hr))
	}
	defer release(sessions)
	var size uint32
	if hr := call(sessions, vtGetSize, uintptr(unsafe.Pointer(&size))); failed(hr) {
		return 0, interfaceErr("get_Size", hrErr(hr))
	}
	n := min(size, maxSessions)
	aumids := make([]string, 0, n)
	items := make([]unsafe.Pointer, 0, n)
	defer func() {
		for _, s := range items {
			release(s)
		}
	}()
	for i := range n {
		var s unsafe.Pointer
		if hr := call(sessions, vtGetAt, uintptr(i), uintptr(unsafe.Pointer(&s))); failed(hr) || s == nil {
			return 0, interfaceErr("GetAt", hrErr(hr))
		}
		items = append(items, s)
		var hs ole.HString
		if hr := call(s, vtSourceAppUserModelID, uintptr(unsafe.Pointer(&hs))); failed(hr) {
			return 0, interfaceErr("get_SourceAppUserModelId", hrErr(hr))
		}
		a := ""
		if hs != 0 {
			a = hs.String()
			_ = ole.DeleteHString(hs)
		}
		aumids = append(aumids, a)
	}
	idx, err := selectSession(aumids, aumid)
	if err != nil {
		return 0, err
	}
	var info unsafe.Pointer
	if hr := call(items[idx], vtGetPlaybackInfo, uintptr(unsafe.Pointer(&info))); failed(hr) || info == nil {
		return 0, interfaceErr("GetPlaybackInfo", hrErr(hr))
	}
	defer release(info)
	var st int32
	if hr := call(info, vtPlaybackStatus, uintptr(unsafe.Pointer(&st))); failed(hr) {
		return 0, interfaceErr("get_PlaybackStatus", hrErr(hr))
	}
	return Status(st), nil
}

// waitAsync 每 10 ms 查一次 IAsyncInfo 的状态直到不再是 Started；不用完成回调（go-ole 没有 WinRT 委托，只调一次的
// 场合轮询足够）。查满 asyncGiveUpTime 仍未完成即取消。
func waitAsync(op unsafe.Pointer) error {
	var info unsafe.Pointer
	if hr := call(op, 0, uintptr(unsafe.Pointer(iidAsyncInfo)), uintptr(unsafe.Pointer(&info))); failed(hr) || info == nil {
		return interfaceErr("QueryInterface(IAsyncInfo)", hrErr(hr))
	}
	defer release(info)
	deadline := time.Now().Add(asyncGiveUpTime)
	for {
		var st int32
		if hr := call(info, vtAsyncStatus, uintptr(unsafe.Pointer(&st))); failed(hr) {
			return interfaceErr("IAsyncInfo.get_Status", hrErr(hr))
		}
		switch st {
		case asyncStarted:
		case asyncCompleted:
			return nil
		default:
			var code int32
			call(info, vtAsyncErrorCode, uintptr(unsafe.Pointer(&code)))
			return interfaceErr(fmt.Sprintf("RequestAsync status %d", st), hrErr(uintptr(uint32(code))))
		}
		if time.Now().After(deadline) {
			call(info, vtAsyncCancel)
			return interfaceErr("RequestAsync", errAsyncIncomplete)
		}
		time.Sleep(asyncPoll)
	}
}

// call 以 vtable 下标调 COM 对象 obj 的方法，返回 HRESULT（写法同 taskbar 包）。
func call(obj unsafe.Pointer, index int, args ...uintptr) uintptr {
	vt := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vt, index*int(unsafe.Sizeof(uintptr(0)))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	return r
}

func release(obj unsafe.Pointer) {
	if obj != nil {
		call(obj, 2)
	}
}

func failed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrErr(hr uintptr) error { return i18n.Errorf("HRESULT 0x%08X", uint32(hr)) }

func interfaceErr(step string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrInterface, step, err)
}
