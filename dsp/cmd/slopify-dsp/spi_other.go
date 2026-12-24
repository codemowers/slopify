//go:build !linux

package main

import "errors"

func openSPI(string) (bus, error) { return nil, errors.New("SPI needs Linux") }
