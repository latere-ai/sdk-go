// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package latere

import (
	"context"
	"testing"
)

func TestItemsStopsWithAnErrorOnACursorItAlreadyGave(t *testing.T) {
	calls := 0
	fetch := func(ctx context.Context, cur string) (*Page[int], error) {
		calls++
		if calls > 50 {
			return nil, context.Canceled
		}
		next := "b"
		if cur == "b" {
			next = "a"
		}
		return &Page[int]{Items: []int{calls}, NextCursor: next}, nil
	}
	var last error
	for _, err := range Items(context.Background(), fetch) {
		last = err
	}
	if last == nil || calls > 4 {
		t.Fatalf("calls = %d, err = %v; want a stop with an error after the cycle", calls, last)
	}
}
