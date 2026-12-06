//go:build !linux

package main

import "errors"

func requestManagedStop(string) error                  { return errors.New("managed sidecars require Linux") }
func enableManagedStop(string, func()) (func(), error) { return nil, requestManagedStop("") }
