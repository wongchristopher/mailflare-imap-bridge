package main

import (
	"errors"
	"fmt"
	"io"
	"testing"
)

func TestConnectionNoise(t *testing.T) {
	for _, e := range []error{
		errors.New("tls: client offered only unsupported versions: [301]"),
		errors.New("no certificate available for '192.0.2.10'"),
		errors.New("write tcp 1.2.3.4:1993->5.6.7.8:1: write: connection reset by peer"),
		fmt.Errorf("read: %w", io.EOF),
	} {
		if !connectionNoise(e) {
			t.Errorf("%v should be noise", e)
		}
	}
	for _, e := range []error{errors.New("database is locked"), errors.New("context canceled")} {
		if connectionNoise(e) {
			t.Errorf("%v should stay an error", e)
		}
	}
}
