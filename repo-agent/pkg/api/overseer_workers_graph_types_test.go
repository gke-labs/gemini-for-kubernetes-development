package api

import (
	"testing"
	"time"
)

func TestLookupWorkersGraphWindow(t *testing.T) {
	t.Run("accepts allow-listed windows", func(t *testing.T) {
		cases := []struct {
			key        string
			wantWindow time.Duration
			wantBucket time.Duration
		}{
			{"6h", 6 * time.Hour, 15 * time.Minute},
			{"24h", 24 * time.Hour, time.Hour},
			{"7d", 7 * 24 * time.Hour, 6 * time.Hour},
		}

		for _, tc := range cases {
			spec, ok := lookupWorkersGraphWindow(tc.key)

			if !ok || spec.window != tc.wantWindow || spec.bucket != tc.wantBucket {
				t.Errorf("lookupWorkersGraphWindow(%q) = (%+v, %v), want (%v, %v, true)", tc.key, spec, ok, tc.wantWindow, tc.wantBucket)
			}
		}
	})

	t.Run("rejects unknown windows", func(t *testing.T) {
		for _, bad := range []string{"", "1h", "99d", "../24h"} {
			_, ok := lookupWorkersGraphWindow(bad)

			if ok {
				t.Errorf("lookupWorkersGraphWindow(%q) = ok, want false", bad)
			}
		}
	})
}
