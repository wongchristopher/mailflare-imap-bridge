package acmecert

import (
	"context"
	"strings"
	"testing"
)

func TestNewValidates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, tc := range []struct {
		o    Options
		want string
	}{
		{Options{Domain: "", AgreeTOS: true}, "host name"},
		{Options{Domain: "localhost", AgreeTOS: true}, "host name"},
		{Options{Domain: "*.example.com", AgreeTOS: true}, "host name"},
		{Options{Domain: "mail.example.com"}, "terms of service"},
	} {
		if _, err := New(ctx, tc.o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want an error about %q", tc.o, err, tc.want)
		}
	}
}
