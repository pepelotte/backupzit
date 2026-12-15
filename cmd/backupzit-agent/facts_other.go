//go:build !linux

package main

import "encoding/json"

// machineFacts is only reported by the Linux restore stick.
func machineFacts() json.RawMessage { return nil }
