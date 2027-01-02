package worker

import (
	"fmt"
	"strings"
	"testing"
)

// startAttempts bounds how often a container start is retried after a reaper race.
const startAttempts = 3

// isReaperRace reports the testcontainers-go failure where the session's Ryuk reaper container,
// shared by every package of one `go test ./...`, is still being removed after the previous
// package's binary exited, so the next package's first container start sees it as "removing".
// The reaper is recreated on the next attempt, so the start is safe to repeat.
func isReaperRace(err error) bool {
	return err != nil && strings.Contains(err.Error(), "reaper") &&
		strings.Contains(err.Error(), `unexpected container status "removing"`)
}

// retryReaperRace runs start up to attempts times, repeating only while it fails with the reaper
// race, and returns the last error. There is no sleep: the race is over once the old reaper is gone
// and the retry creates a fresh one.
func retryReaperRace(attempts int, start func() error) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = start(); !isReaperRace(err) {
			return err
		}
	}
	return err
}

// The message CI printed for the flake (runs 53171291561 and 53175954362), wrapped as testcontainers does.
const reaperRaceMessage = `run postgres: generic container: create container: reaper: from container "96c19991": ` +
	`wait for reaper 96c19991: unexpected container status "removing"`

func TestRetryReaperRace(t *testing.T) {
	other := fmt.Errorf("pull access denied")
	race := fmt.Errorf("%s", reaperRaceMessage)
	tests := []struct {
		name      string
		errs      []error
		wantErr   error
		wantCalls int
	}{
		{"succeeds first time", []error{nil}, nil, 1},
		{"recovers after the reaper race", []error{race, race, nil}, nil, 3},
		{"gives up after the attempts", []error{race, race, race}, race, 3},
		{"does not retry another failure", []error{other}, other, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			err := retryReaperRace(startAttempts, func() error {
				e := tt.errs[calls]
				calls++
				return e
			})
			if err != tt.wantErr {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if calls != tt.wantCalls {
				t.Errorf("calls = %d, want %d", calls, tt.wantCalls)
			}
		})
	}
}
