//go:build windows && !nocfapi

package cfmove

import (
	"context"
	"encoding/binary"
	"errors"
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type stream struct {
	Name string
	Size int64
	Hash string
}

// Bounded metadata-only enumeration follows the existing WC conversion
// contract. It does not read the primary stream of an online placeholder.
func streams(h windows.Handle) ([]stream, error) {
	for size := 4096; size <= 1<<20; size *= 2 {
		aligned := make([]uint64, (size+7)/8)
		raw := unsafe.Slice((*byte)(unsafe.Pointer(&aligned[0])), size)
		err := windows.GetFileInformationByHandleEx(h, windows.FileStreamInfo, &raw[0], uint32(len(raw)))
		if errors.Is(err, windows.ERROR_HANDLE_EOF) {
			return nil, nil
		}
		if errors.Is(err, windows.ERROR_MORE_DATA) || errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return parseStreams(raw)
	}
	return nil, errors.New("Cloud Files stream inventory exceeds limit")
}
func parseStreams(raw []byte) ([]stream, error) {
	var out []stream
	seen := map[string]bool{}
	for offset := 0; ; {
		if offset+24 > len(raw) {
			return nil, errors.New("invalid stream observation")
		}
		next := binary.LittleEndian.Uint32(raw[offset:])
		length := binary.LittleEndian.Uint32(raw[offset+4:])
		size := int64(binary.LittleEndian.Uint64(raw[offset+8:]))
		if length == 0 || length%2 != 0 || uint64(offset)+24+uint64(length) > uint64(len(raw)) || size < 0 {
			return nil, errors.New("invalid stream name or size")
		}
		words := make([]uint16, length/2)
		for i := range words {
			words[i] = binary.LittleEndian.Uint16(raw[offset+24+i*2:])
		}
		name := windows.UTF16ToString(words)
		back, err := windows.UTF16FromString(name)
		if err != nil || len(back) != len(words)+1 {
			return nil, errors.New("invalid stream Unicode")
		}
		for i, c := range words {
			if back[i] != c {
				return nil, errors.New("noncanonical stream Unicode")
			}
		}
		if name != "::$DATA" {
			value := strings.TrimSuffix(strings.TrimPrefix(name, ":"), ":$DATA")
			if !strings.HasPrefix(name, ":") || !strings.HasSuffix(name, ":$DATA") || value == "" || len(value) > 1020 || strings.ContainsAny(value, "\\/:\x00") || seen[strings.ToLower(name)] || len(out) >= 128 {
				return nil, errors.New("unsupported NTFS stream")
			}
			seen[strings.ToLower(name)] = true
			out = append(out, stream{Name: name, Size: size})
		}
		if next == 0 {
			break
		}
		if next%8 != 0 || next < 24+length || uint64(offset)+uint64(next)+24 > uint64(len(raw)) {
			return nil, errors.New("invalid stream chain")
		}
		offset += int(next)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func streamHashes(ctx context.Context, path string, list []stream) ([]stream, error) {
	for i := range list {
		hash, err := hashResident(ctx, path+list[i].Name)
		if err != nil {
			return nil, err
		}
		list[i].Hash = hash
	}
	return list, nil
}
