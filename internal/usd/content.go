package usd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	zipLocalHeaderSignature   = 0x04034b50
	zipCentralSignature       = 0x02014b50
	zipEndSignature           = 0x06054b50
	zipEndMinBytes            = 22
	zipEndSearchBytes         = zipEndMinBytes + 0xffff
	zipCentralHeaderBytes     = 46
	maxCentralDirectoryBytes  = 8 << 20
	declaredSizeSlack         = 4096
	zip64Sentinel             = 0xffffffff
	maxCompressedEntriesNamed = 5
)

var (
	usdaMagic = []byte("#usda")
	usdcMagic = []byte("PXR-USDC")
)

// CheckContent is the structural check the gateway runs on an OpenUSD file
// when it arrives: the magic bytes of a layer against its extension, and the
// zip structure of a .usdz. A read failure is returned as an error; a bad
// file is a Finding with code FILE_INVALID.
func CheckContent(path, absPath string) (*Finding, error) {
	ext := ExtensionOf(path)
	if ext == "" {
		return nil, nil
	}
	f, err := os.Open(absPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if ext == "usdz" {
		return checkUSDZ(path, f)
	}
	var head [8]byte
	n, err := io.ReadFull(f, head[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	text := bytes.HasPrefix(head[:n], usdaMagic)
	crate := bytes.HasPrefix(head[:n], usdcMagic)
	switch {
	case ext == "usda" && crate:
		return invalid(path, "%s has a .usda extension but its content is binary USD crate; rename it with a .usdc extension", path), nil
	case ext == "usdc" && text:
		return invalid(path, "%s has a .usdc extension but its content is text USD; rename it with a .usda extension", path), nil
	case !text && !crate:
		return invalid(path, "%s is not a recognizable USD file (expected a #usda or PXR-USDC signature)", path), nil
	}
	return nil, nil
}

func invalid(path, format string, args ...any) *Finding {
	return &Finding{Code: FileInvalid, Path: path, Message: fmt.Sprintf(format, args...)}
}

type zipEntry struct {
	name           string
	method         uint16
	compressedSize uint32
}

// checkUSDZ reads the zip signature, the end-of-central-directory record and
// the central directory, never an entry's content: every entry must be stored
// uncompressed and the declared sizes must fit the file.
func checkUSDZ(path string, f *os.File) (*Finding, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	var signature [4]byte
	if n, err := io.ReadFull(f, signature[:]); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	} else if n < 4 || binary.LittleEndian.Uint32(signature[:]) != zipLocalHeaderSignature {
		return invalid(path, "%s is not a valid .usdz archive (missing zip signature)", path), nil
	}
	corrupt := invalid(path, "%s declares more content than the file holds; the archive is truncated or corrupt", path)

	entries, ok, err := centralDirectory(f, size)
	if err != nil {
		return nil, err
	}
	if !ok {
		return corrupt, nil
	}
	var compressed []string
	var declared int64
	for _, e := range entries {
		if e.method != 0 {
			compressed = append(compressed, e.name)
		}
		declared += int64(e.compressedSize)
	}
	if len(compressed) > 0 {
		named := compressed
		if len(named) > maxCompressedEntriesNamed {
			named = append(named[:maxCompressedEntriesNamed:maxCompressedEntriesNamed], "...")
		}
		return invalid(path, "%s contains compressed entries (%s); a .usdz must store its files uncompressed; repackage with 'zip -0' or re-export", path, strings.Join(named, ", ")), nil
	}
	if declared > size+declaredSizeSlack {
		return corrupt, nil
	}
	return nil, nil
}

// centralDirectory returns the entries of the zip, or ok false when the end
// record or the directory cannot be found or is implausible.
func centralDirectory(f io.ReaderAt, size int64) (entries []zipEntry, ok bool, err error) {
	tail := int64(zipEndSearchBytes)
	if tail > size {
		tail = size
	}
	buf := make([]byte, tail)
	if _, err := f.ReadAt(buf, size-tail); err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	end := -1
	for i := len(buf) - zipEndMinBytes; i >= 0; i-- {
		if binary.LittleEndian.Uint32(buf[i:]) == zipEndSignature {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, false, nil
	}
	count := int(binary.LittleEndian.Uint16(buf[end+10:]))
	cdSize := int64(binary.LittleEndian.Uint32(buf[end+12:]))
	cdOffset := int64(binary.LittleEndian.Uint32(buf[end+16:]))
	if cdSize == zip64Sentinel || cdOffset == zip64Sentinel || cdSize > maxCentralDirectoryBytes || cdOffset+cdSize > size {
		return nil, false, nil
	}
	dir := make([]byte, cdSize)
	if _, err := f.ReadAt(dir, cdOffset); err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	pos := 0
	for i := 0; i < count; i++ {
		if pos+zipCentralHeaderBytes > len(dir) || binary.LittleEndian.Uint32(dir[pos:]) != zipCentralSignature {
			return nil, false, nil
		}
		method := binary.LittleEndian.Uint16(dir[pos+10:])
		compressedSize := binary.LittleEndian.Uint32(dir[pos+20:])
		nameLen := int(binary.LittleEndian.Uint16(dir[pos+28:]))
		extraLen := int(binary.LittleEndian.Uint16(dir[pos+30:]))
		commentLen := int(binary.LittleEndian.Uint16(dir[pos+32:]))
		nameStart := pos + zipCentralHeaderBytes
		if nameStart+nameLen > len(dir) {
			return nil, false, nil
		}
		entries = append(entries, zipEntry{name: string(dir[nameStart : nameStart+nameLen]), method: method, compressedSize: compressedSize})
		pos = nameStart + nameLen + extraLen + commentLen
	}
	return entries, true, nil
}
