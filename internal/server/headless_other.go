//go:build !darwin

package server

import "errors"

func onlineDisplays() ([]uint32, error) { return nil, errors.New("macOS only") }
