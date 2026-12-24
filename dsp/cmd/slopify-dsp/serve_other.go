//go:build !linux

package main

import "errors"

func serve(*dsp, []string) error { return errors.New("serve needs Linux") }
