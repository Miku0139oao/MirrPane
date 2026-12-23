// Package obsfeedtest builds synthetic native DLL images for tests. It is
// imported only by _test.go files.
package obsfeedtest

import (
	"encoding/binary"
	"strings"
)

// BuildDLL returns a minimal PE32+ (x64) image whose export table exports two
// data symbols: MirrPaneShmProtocol (uint32) and MirrPaneShmMagic (uint64),
// holding protocol and magic. payload is appended after the symbols so two
// builds with the same protocol still differ in bytes and size, like real
// rebuilt DLLs. The image is parseable (debug/pe, obsfeed.InspectDLL) but not
// loadable by Windows.
func BuildDLL(protocol uint32, magic uint64, payload []byte) []byte {
	const (
		headerBytes = 0x200
		sectionRVA  = 0x1000
	)
	// Section contents, relative to the section start.
	const (
		dirOff   = 0x000 // IMAGE_EXPORT_DIRECTORY (40 bytes)
		funcsOff = 0x028 // AddressOfFunctions[2]
		namesOff = 0x030 // AddressOfNames[2]
		ordsOff  = 0x038 // AddressOfNameOrdinals[2]
		strOff   = 0x040 // DLL name and export names, NUL-terminated
		dataOff  = 0x080 // exported values, 8-byte aligned
	)
	dllName := "test.dll\x00"
	magicName := "MirrPaneShmMagic\x00"
	protocolName := "MirrPaneShmProtocol\x00"
	stringsLen := len(dllName) + len(magicName) + len(protocolName)
	if strOff+stringsLen > dataOff {
		panic("obsfeedtest: export strings overflow the data offset")
	}
	protocolRVA := uint32(sectionRVA + dataOff)
	magicRVA := uint32(sectionRVA + dataOff + 8)
	sectionLen := dataOff + 16 + len(payload)
	rawSize := (sectionLen + 0x1FF) &^ 0x1FF

	img := make([]byte, headerBytes+rawSize)
	// DOS header.
	copy(img[0:], "MZ")
	binary.LittleEndian.PutUint32(img[0x3C:], 0x40)
	// PE signature and COFF header.
	copy(img[0x40:], "PE\x00\x00")
	coff := img[0x44:]
	binary.LittleEndian.PutUint16(coff[0:], 0x8664) // IMAGE_FILE_MACHINE_AMD64
	binary.LittleEndian.PutUint16(coff[2:], 1)      // NumberOfSections
	binary.LittleEndian.PutUint16(coff[16:], 240)   // SizeOfOptionalHeader
	binary.LittleEndian.PutUint16(coff[18:], 0x2022)
	// Optional header (PE32+).
	oh := img[0x58:]
	binary.LittleEndian.PutUint16(oh[0:], 0x20B)
	binary.LittleEndian.PutUint32(oh[32:], 0x1000)                  // SectionAlignment
	binary.LittleEndian.PutUint32(oh[36:], 0x200)                   // FileAlignment
	binary.LittleEndian.PutUint32(oh[56:], 0x1000+uint32(rawSize))  // SizeOfImage
	binary.LittleEndian.PutUint32(oh[60:], headerBytes)             // SizeOfHeaders
	binary.LittleEndian.PutUint16(oh[68:], 2)                       // Subsystem: GUI
	binary.LittleEndian.PutUint32(oh[108:], 16)                     // NumberOfRvaAndSizes
	binary.LittleEndian.PutUint32(oh[112:], sectionRVA)             // DataDirectory[0]: export RVA
	binary.LittleEndian.PutUint32(oh[116:], uint32(dataOff-dirOff)) // export directory size (stops before the exported data)
	// Section header.
	sh := img[0x58+240:]
	copy(sh[0:], ".rdata\x00\x00")
	binary.LittleEndian.PutUint32(sh[8:], uint32(sectionLen)) // VirtualSize
	binary.LittleEndian.PutUint32(sh[12:], sectionRVA)        // VirtualAddress
	binary.LittleEndian.PutUint32(sh[16:], uint32(rawSize))   // SizeOfRawData
	binary.LittleEndian.PutUint32(sh[20:], headerBytes)       // PointerToRawData
	binary.LittleEndian.PutUint32(sh[36:], 0x40000040)        // initialized data, readable

	sec := img[headerBytes:]
	rva := func(off int) uint32 { return uint32(sectionRVA + off) }
	// Strings.
	nameRVAs := map[string]uint32{}
	pos := strOff
	for _, s := range []string{dllName, magicName, protocolName} {
		copy(sec[pos:], s)
		nameRVAs[strings.TrimRight(s, "\x00")] = rva(pos)
		pos += len(s)
	}
	// Export directory.
	dir := sec[dirOff:]
	binary.LittleEndian.PutUint32(dir[12:], nameRVAs["test.dll"])
	binary.LittleEndian.PutUint32(dir[16:], 1) // Base
	binary.LittleEndian.PutUint32(dir[20:], 2) // NumberOfFunctions
	binary.LittleEndian.PutUint32(dir[24:], 2) // NumberOfNames
	binary.LittleEndian.PutUint32(dir[28:], rva(funcsOff))
	binary.LittleEndian.PutUint32(dir[32:], rva(namesOff))
	binary.LittleEndian.PutUint32(dir[36:], rva(ordsOff))
	// Sorted name pointer table: Magic, Protocol.
	binary.LittleEndian.PutUint32(sec[funcsOff:], magicRVA)
	binary.LittleEndian.PutUint32(sec[funcsOff+4:], protocolRVA)
	binary.LittleEndian.PutUint32(sec[namesOff:], nameRVAs["MirrPaneShmMagic"])
	binary.LittleEndian.PutUint32(sec[namesOff+4:], nameRVAs["MirrPaneShmProtocol"])
	binary.LittleEndian.PutUint16(sec[ordsOff:], 0)
	binary.LittleEndian.PutUint16(sec[ordsOff+2:], 1)
	// Exported values.
	binary.LittleEndian.PutUint32(sec[dataOff:], protocol)
	binary.LittleEndian.PutUint64(sec[dataOff+8:], magic)
	copy(sec[dataOff+16:], payload)
	return img
}
