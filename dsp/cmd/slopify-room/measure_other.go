//go:build !linux

package main

import (
	"context"
	"errors"
)

var errLinux = errors.New("measuring needs Linux")

func describe(string, status) any                                  { return struct{}{} }
func measure(context.Context, string, string, string, store) error { return errLinux }
func apply(string, store) error                                    { return errLinux }
