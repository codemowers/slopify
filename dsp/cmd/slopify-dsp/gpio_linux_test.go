package main

import (
	"testing"
	"unsafe"
)

func TestKernelStructSizes(t *testing.T) {
	if a, b := unsafe.Sizeof(lineRequest{}), unsafe.Sizeof(lineValues{}); a != 592 || b != 16 {
		t.Errorf("%d and %d bytes", a, b)
	}
}
