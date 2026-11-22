package config

import (
	"bufio"
	"encoding/binary"
	"io"
	"os"
	"strings"
)

// Read GGUF metadata, stopping as soon as the architecture and its context
// length are known. A cache may contain adapters, image models and audio
// components that have a valid GGUF header but cannot serve text.
func languageGGUF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	r := bufio.NewReader(io.LimitReader(f, 64<<20))
	var header struct {
		Magic         [4]byte
		Version       uint32
		Tensors, Keys uint64
	}
	if binary.Read(r, binary.LittleEndian, &header) != nil || string(header.Magic[:]) != "GGUF" || header.Version < 2 || header.Version > 3 || header.Tensors == 0 || header.Keys > 1<<20 {
		return false
	}
	var arch, ctxArch string
	typedModel := false
	for range header.Keys {
		key, ok := ggufString(r, 65536)
		if !ok {
			return false
		}
		var typ uint32
		if binary.Read(r, binary.LittleEndian, &typ) != nil {
			return false
		}
		switch {
		case typ == 8 && (key == "general.architecture" || key == "general.type"):
			value, ok := ggufString(r, 4096)
			if !ok {
				return false
			}
			if key == "general.architecture" {
				arch = value
			} else {
				if value != "model" {
					return false
				}
				typedModel = true
			}
		case typ == 4 && strings.HasSuffix(key, ".context_length"):
			var n uint32
			if binary.Read(r, binary.LittleEndian, &n) != nil {
				return false
			}
			if n > 0 {
				ctxArch = strings.TrimSuffix(key, ".context_length")
			}
		default:
			if !skipGGUFValue(r, typ) {
				return false
			}
		}
		if typedModel && arch != "" && ctxArch == arch {
			return true
		}
	}
	return arch != "" && ctxArch == arch
}

func ggufString(r io.Reader, limit uint64) (string, bool) {
	var n uint64
	if binary.Read(r, binary.LittleEndian, &n) != nil || n > limit {
		return "", false
	}
	buf := make([]byte, n)
	_, err := io.ReadFull(r, buf)
	return string(buf), err == nil
}

func skipGGUFValue(r io.Reader, typ uint32) bool {
	count := uint64(1)
	if typ == 9 {
		if binary.Read(r, binary.LittleEndian, &typ) != nil || binary.Read(r, binary.LittleEndian, &count) != nil || count > 64<<20 {
			return false
		}
	}
	if typ == 8 {
		for range count {
			var n uint64
			if binary.Read(r, binary.LittleEndian, &n) != nil || n > 64<<20 {
				return false
			}
			if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return false
			}
		}
		return true
	}
	widths := [...]int64{1, 1, 2, 2, 4, 4, 4, 1, 0, 0, 8, 8, 8}
	if typ >= uint32(len(widths)) || widths[typ] == 0 {
		return false
	}
	_, err := io.CopyN(io.Discard, r, int64(count)*widths[typ])
	return err == nil
}
