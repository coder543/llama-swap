//go:build !darwin || !arm64 || !cgo

package router

import "errors"

func sampleMetal() (metalSample, error) {
	return metalSample{}, errors.New("dynamicMemory requires Apple Silicon and a cgo-enabled build")
}
