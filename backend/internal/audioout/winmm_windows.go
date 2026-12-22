//go:build windows

package audioout

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows waveOut constants.
const (
	waveMapper                 = 0xFFFFFFFF
	callbackNull               = 0x00000000
	callbackEvent              = 0x00050000
	whdrDone                   = 0x00000001
	waveFormatPCM              = 1
	threadPriorityTimeCritical = 15
)

var (
	winmm    = windows.NewLazySystemDLL("winmm.dll")
	avrt     = windows.NewLazySystemDLL("avrt.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procWaveOutOpen       = winmm.NewProc("waveOutOpen")
	procWaveOutClose      = winmm.NewProc("waveOutClose")
	procWaveOutPrepare    = winmm.NewProc("waveOutPrepareHeader")
	procWaveOutUnprepare  = winmm.NewProc("waveOutUnprepareHeader")
	procWaveOutWrite      = winmm.NewProc("waveOutWrite")
	procWaveOutReset      = winmm.NewProc("waveOutReset")
	procWaveOutGetNumDevs = winmm.NewProc("waveOutGetNumDevs")
	procWaveOutGetDevCaps = winmm.NewProc("waveOutGetDevCapsW")
	procWaveOutMessage    = winmm.NewProc("waveOutMessage")
	procTimeBeginPeriod   = winmm.NewProc("timeBeginPeriod")
	procTimeEndPeriod     = winmm.NewProc("timeEndPeriod")

	procAvSetMmThreadCharacteristicsW   = avrt.NewProc("AvSetMmThreadCharacteristicsW")
	procAvRevertMmThreadCharacteristics = avrt.NewProc("AvRevertMmThreadCharacteristics")
	procSetThreadPriority               = kernel32.NewProc("SetThreadPriority")
)

var errNoOutputDevice = errors.New("audioout: no output device")

// waveformatex mirrors the Win32 structure. Only the plain PCM fields are used.
type waveformatex struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	Size           uint16
}

// wavehdr mirrors WAVEHDR.
type wavehdr struct {
	Data          uintptr
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	Loops         uint32
	Next          uintptr
	Reserved      uintptr
}

// OutputDevice is one waveOut output device currently present on the machine.
type OutputDevice struct {
	// Name is the device's friendly name (WAVEOUTCAPSW.szPname).
	Name string
	// ID is the waveOut device index passed to waveOutOpen.
	ID uint32
}

// waveOutCaps mirrors WAVEOUTCAPSW. The WCHAR name stays a uint16 array so the
// layout matches the Win32 structure without a syscall string conversion.
type waveOutCaps struct {
	Mid           uint16
	Pid           uint16
	DriverVersion uint32
	Name          [32]uint16
	Formats       uint32
	Channels      uint16
	Reserved1     uint16
	Support       uint32
}

// OutputDevices returns the waveOut output devices currently present, in
// waveOut index order. A slot whose capabilities cannot be queried (for
// example, a device removed between the count and the query) is skipped.
func OutputDevices() ([]OutputDevice, error) {
	n, _, _ := procWaveOutGetNumDevs.Call()
	devices := make([]OutputDevice, 0, n)
	var lastErr uintptr
	for i := uintptr(0); i < n; i++ {
		var caps waveOutCaps
		ret, _, _ := procWaveOutGetDevCaps.Call(i,
			uintptr(unsafe.Pointer(&caps)), unsafe.Sizeof(caps))
		if ret != 0 {
			lastErr = ret
			continue
		}
		name := strings.TrimSpace(windows.UTF16ToString(caps.Name[:]))
		if name == "" {
			continue
		}
		devices = append(devices, OutputDevice{Name: name, ID: uint32(i)})
	}
	if n > 0 && len(devices) == 0 {
		return nil, fmt.Errorf("audioout: waveOutGetDevCapsW: %d", lastErr)
	}
	return devices, nil
}

// DefaultOutputDevice returns the device the wave mapper currently selects as
// the system default. It fails when the preferred endpoint cannot be
// determined or is not among the present devices.
func DefaultOutputDevice() (OutputDevice, error) {
	const preferredGet = 0x2000 + 21 // DRVM_MAPPER_PREFERRED_GET, mmddk.h
	var id, flags uint32
	ret, _, _ := procWaveOutMessage.Call(waveMapper, preferredGet, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&flags)))
	if ret != 0 {
		return OutputDevice{}, fmt.Errorf("audioout: query preferred wave device: %d", ret)
	}
	if id == waveMapper {
		return OutputDevice{}, errNoOutputDevice
	}
	devices, err := OutputDevices()
	if err != nil {
		return OutputDevice{}, err
	}
	for _, d := range devices {
		if d.ID == id {
			return d, nil
		}
	}
	return OutputDevice{}, errNoOutputDevice
}

// elevatePumpThread binds the audio pump to one OS thread and joins Windows's
// MMCSS "Pro Audio" class so 60 fps D3D11VA/sws_scale work cannot preempt
// waveOut header refills.
func elevatePumpThread() func() {
	runtime.LockOSThread()
	var mmcss uintptr
	if procAvSetMmThreadCharacteristicsW.Find() == nil {
		if name, err := windows.UTF16PtrFromString("Pro Audio"); err == nil {
			var taskIndex uint32
			h, _, _ := procAvSetMmThreadCharacteristicsW.Call(
				uintptr(unsafe.Pointer(name)),
				uintptr(unsafe.Pointer(&taskIndex)))
			runtime.KeepAlive(name)
			mmcss = h
		}
	}
	if mmcss == 0 && procSetThreadPriority.Find() == nil {
		if th, err := windows.GetCurrentThread(); err == nil {
			procSetThreadPriority.Call(uintptr(th), uintptr(threadPriorityTimeCritical))
		}
	}
	return func() {
		if mmcss != 0 && procAvRevertMmThreadCharacteristics.Find() == nil {
			procAvRevertMmThreadCharacteristics.Call(mmcss)
		}
		runtime.UnlockOSThread()
	}
}

// Ask the same wave mapper used by waveOutOpen for the current endpoint ID.
// Two endpoints can share a model and display name, and wave IDs can be reused.
func defaultDeviceSignature() (string, error) {
	const preferredGet = 0x2000 + 21 // DRVM_MAPPER_PREFERRED_GET, mmddk.h
	var id, flags uint32
	ret, _, _ := procWaveOutMessage.Call(waveMapper, preferredGet, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&flags)))
	if ret != 0 {
		return "", fmt.Errorf("audioout: query preferred wave device: %d", ret)
	}
	if id == waveMapper {
		return "", errNoOutputDevice
	}
	return deviceSignature(uintptr(id))
}

// deviceSignature returns the endpoint instance ID of one waveOut device id.
// It is used to watch a pinned device that was opened by id rather than
// through the mapper.
func deviceSignature(id uintptr) (string, error) {
	const (
		instanceID   = 0x0800 + 17 // DRV_QUERYFUNCTIONINSTANCEID
		instanceSize = 0x0800 + 18 // DRV_QUERYFUNCTIONINSTANCEIDSIZE
	)
	var size uint32
	ret, _, _ := procWaveOutMessage.Call(id, instanceSize, uintptr(unsafe.Pointer(&size)), 0)
	if ret != 0 || size < 2 || size > 65536 || size%2 != 0 {
		return "", fmt.Errorf("audioout: query endpoint ID size: %d (%d bytes)", ret, size)
	}
	buf := make([]uint16, size/2)
	ret, _, _ = procWaveOutMessage.Call(id, instanceID, uintptr(unsafe.Pointer(&buf[0])), uintptr(size))
	if ret != 0 {
		return "", fmt.Errorf("audioout: query endpoint ID: %d", ret)
	}
	return windows.UTF16ToString(buf), nil
}
