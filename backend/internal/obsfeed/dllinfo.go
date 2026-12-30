package obsfeed

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
)

// Native DLLs built from obs-plugin/src/mirrpane_shm.c export their protocol
// identity as data symbols (MirrPaneShmProtocol and MirrPaneShmMagic).
// InspectDLL reads them from the PE export table, so the app can check a
// bundled component without loading it: the OBS plugin imports obs.dll and
// cannot be loaded outside OBS, and loading the DirectShow filter just to ask
// its version would lock the file and run its DllMain.
const (
	dllProtocolSymbol = "MirrPaneShmProtocol"
	dllMagicSymbol    = "MirrPaneShmMagic"
)

// DLLInfo is the shared-memory protocol a native component was built for.
type DLLInfo struct {
	Protocol uint32
	Magic    uint64
}

// InspectDLL reads the protocol identity exported by a MirrPane native DLL
// (the OBS plugin or the DirectShow virtual camera). It never loads the file.
func InspectDLL(path string) (DLLInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return DLLInfo{}, err
	}
	return inspectDLLBytes(data)
}

// InspectDLLBytes reads the protocol identity exported by a MirrPane native DLL
// from an already-read image buffer, avoiding a second read or TOCTOU window.
func InspectDLLBytes(data []byte) (DLLInfo, error) {
	return inspectDLLBytes(data)
}

func inspectDLLBytes(data []byte) (DLLInfo, error) {
	f, err := pe.NewFile(bytes.NewReader(data))
	if err != nil {
		return DLLInfo{}, fmt.Errorf("obsfeed: %w", err)
	}
	defer f.Close()
	if f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
		return DLLInfo{}, fmt.Errorf("obsfeed: DLL machine type %#x is not x64", f.Machine)
	}
	oh, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		return DLLInfo{}, errors.New("obsfeed: DLL has no PE32+ optional header")
	}
	export := oh.DataDirectory[0] // IMAGE_DIRECTORY_ENTRY_EXPORT
	if export.VirtualAddress == 0 || export.Size < 40 {
		return DLLInfo{}, errors.New("obsfeed: DLL has no export table")
	}
	dir, ok := rvaToData(data, f.Sections, export.VirtualAddress, 40)
	if !ok {
		return DLLInfo{}, errors.New("obsfeed: DLL export directory is outside the file")
	}
	numFuncs := binary.LittleEndian.Uint32(dir[20:])
	numNames := binary.LittleEndian.Uint32(dir[24:])
	addrFuncs := binary.LittleEndian.Uint32(dir[28:])
	addrNames := binary.LittleEndian.Uint32(dir[32:])
	addrOrds := binary.LittleEndian.Uint32(dir[36:])
	if numNames == 0 || numNames > 1<<20 {
		return DLLInfo{}, fmt.Errorf("obsfeed: DLL exports %d names", numNames)
	}
	rva, err := findExport(data, f.Sections, export, numFuncs, numNames, addrFuncs, addrNames, addrOrds, dllProtocolSymbol)
	if err != nil {
		return DLLInfo{}, err
	}
	protocol, ok := rvaToData(data, f.Sections, rva, 4)
	if !ok {
		return DLLInfo{}, errors.New("obsfeed: protocol symbol is outside the file")
	}
	magicRVA, err := findExport(data, f.Sections, export, numFuncs, numNames, addrFuncs, addrNames, addrOrds, dllMagicSymbol)
	if err != nil {
		return DLLInfo{}, err
	}
	magic, ok := rvaToData(data, f.Sections, magicRVA, 8)
	if !ok {
		return DLLInfo{}, errors.New("obsfeed: magic symbol is outside the file")
	}
	return DLLInfo{
		Protocol: binary.LittleEndian.Uint32(protocol),
		Magic:    binary.LittleEndian.Uint64(magic),
	}, nil
}

// findExport locates the data exported under name and returns its RVA. A
// forwarder (a name exported as a string "other.dll.symbol") is rejected:
// the protocol symbols are data defined by the DLL itself.
func findExport(data []byte, sections []*pe.Section, dir pe.DataDirectory, numFuncs, numNames, addrFuncs, addrNames, addrOrds uint32, name string) (uint32, error) {
	names, ok := rvaToData(data, sections, addrNames, int(numNames)*4)
	if !ok {
		return 0, errors.New("obsfeed: DLL export name table is outside the file")
	}
	ords, ok := rvaToData(data, sections, addrOrds, int(numNames)*2)
	if !ok {
		return 0, errors.New("obsfeed: DLL export ordinal table is outside the file")
	}
	for i := uint32(0); i < numNames; i++ {
		nameRVA := binary.LittleEndian.Uint32(names[i*4:])
		sym, ok := cstringAt(data, sections, nameRVA)
		if !ok || sym != name {
			continue
		}
		ordinal := binary.LittleEndian.Uint16(ords[i*2:])
		if uint32(ordinal) >= numFuncs {
			return 0, fmt.Errorf("obsfeed: export %s ordinal %d out of range", name, ordinal)
		}
		entryRVA := uint64(addrFuncs) + uint64(ordinal)*4
		if entryRVA > math.MaxUint32 {
			return 0, fmt.Errorf("obsfeed: export %s entry RVA overflows", name)
		}
		funcRVA, ok := readU32At(data, sections, uint32(entryRVA))
		if !ok {
			return 0, fmt.Errorf("obsfeed: export %s has no function entry", name)
		}
		if funcRVA >= dir.VirtualAddress && funcRVA < dir.VirtualAddress+dir.Size {
			return 0, fmt.Errorf("obsfeed: export %s is a forwarder", name)
		}
		return funcRVA, nil
	}
	return 0, fmt.Errorf("obsfeed: DLL does not export %s (built without the protocol identity)", name)
}

// rvaToData returns n bytes starting at rva. Only file-backed bytes of the
// image are visible (headers and the raw data of each section).
func rvaToData(data []byte, sections []*pe.Section, rva uint32, n int) ([]byte, bool) {
	if n < 0 {
		return nil, false
	}
	for _, s := range sections {
		start := s.VirtualAddress
		raw := s.Size
		if rva < start || uint64(rva)+uint64(n) > uint64(start)+uint64(raw) {
			continue
		}
		off := uint64(s.Offset) + uint64(rva-start)
		if off+uint64(n) > uint64(len(data)) {
			return nil, false
		}
		return data[off : off+uint64(n)], true
	}
	return nil, false
}

func readU32At(data []byte, sections []*pe.Section, rva uint32) (uint32, bool) {
	b, ok := rvaToData(data, sections, rva, 4)
	if !ok {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b), true
}

func cstringAt(data []byte, sections []*pe.Section, rva uint32) (string, bool) {
	for _, s := range sections {
		if rva < s.VirtualAddress || rva >= s.VirtualAddress+s.Size {
			continue
		}
		off := uint64(s.Offset) + uint64(rva-s.VirtualAddress)
		if off >= uint64(len(data)) {
			return "", false
		}
		end := off
		for end < uint64(len(data)) && end-off < 256 && data[end] != 0 {
			end++
		}
		if end == uint64(len(data)) || data[end] != 0 {
			return "", false
		}
		return string(data[off:end]), true
	}
	return "", false
}
