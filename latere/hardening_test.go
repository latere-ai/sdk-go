// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package latere

import (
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
