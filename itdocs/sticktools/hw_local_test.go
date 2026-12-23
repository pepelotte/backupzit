//go:build hwlocal

package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// go test -tags hwlocal -run TestHWLocal: runs the tests shortened on this computer.
func TestHWLocal(t *testing.T) {
	hwMinute = 10 * time.Second
	reportsDir = t.TempDir()
	if d := os.Getenv("HW_OUT"); d != "" {
		reportsDir = d
	}
	for _, x := range []hwRequest{{Test: "gpu", Minutes: 12}} {
		j := &Job{}
		res, err := runHWTest(context.Background(), j, x, hwTests[x.Test].Title)
		if err != nil {
			t.Fatal(err)
		}
		r := res.(map[string]any)["report"].(map[string]any)
		fmt.Println(x.Test, r["verdict"], r["headline"], r["pdf"], r["pdf_error"])
		for _, f := range r["findings"].([]finding) {
			fmt.Println("   ", f.Level, f.Text)
		}
	}
}
