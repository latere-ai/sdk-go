// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package latere

import (
	"math"
	"testing"
	"time"
)

func TestAHugeRetryAfterIsALongWaitNeverANegativeOne(t *testing.T) {
	now := time.Now()
	for _, v := range []string{"9223372037", "99999999999", "18446744074", "99999999999999999999999"} {
		if d := retryAfter(v, now); d <= DefaultMaxBackoff {
			t.Errorf("Retry-After %s read as %v; want a wait longer than MaxBackoff", v, d)
		}
	}
	if d := retryAfter("-99999999999999999999999", now); d != 0 {
		t.Errorf("a huge negative Retry-After read as %v, want 0", d)
	}
}

func TestTransferTimeDoesNotOverflow(t *testing.T) {
	if d := TransferTime(math.MaxInt64); d <= 0 {
		t.Fatalf("TransferTime(MaxInt64) = %v", d)
	}
	if got, want := TransferTime(16<<20+1), 4*time.Minute; got != want {
		t.Fatalf("TransferTime(16 MiB + 1) = %v, want %v", got, want)
	}
	if got, want := TransferTime(16<<20), 2*time.Minute; got != want {
		t.Fatalf("TransferTime(16 MiB) = %v, want %v", got, want)
	}
}
