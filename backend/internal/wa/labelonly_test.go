package wa

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// The indicator reads "Menyinkronkan label", so the other two collections must
// not be able to move it.
func TestLabelOnly(t *testing.T) {
	// The case seen in production: labels read, read state still on the phone.
	got := labelOnly(appStateOutcome{
		OK:         []string{"regular", "regular_high"},
		Recovering: []string{"regular_low"},
		Wedged:     []string{"regular_high"},
		Errors:     []error{errors.New("regular_low: mismatching LTHash")},
	})
	if !reflect.DeepEqual(got, appStateOutcome{OK: []string{"regular"}}) {
		t.Errorf("another collection reached the label outcome: %+v", got)
	}

	// The label collection itself still counts, whatever became of it.
	got = labelOnly(appStateOutcome{
		Recovering: []string{"regular", "regular_low"},
		Errors: []error{
			fmt.Errorf("regular: %w", errors.New("refused")),
			context.DeadlineExceeded,
		},
	})
	if !reflect.DeepEqual(got.Recovering, []string{"regular"}) || len(got.Errors) != 2 {
		t.Errorf("a label failure was dropped: %+v", got)
	}
}
