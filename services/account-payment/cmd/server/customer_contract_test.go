package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// customerStateChangeUsers returns the non-test, non-comment lines of the customer-management
// service's Go sources (outside its constants file) that name the stateChange event.
func customerStateChangeUsers(t *testing.T, root string) []string {
	t.Helper()
	var users []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || filepath.Base(path) == "constants.go" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(raw), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "//") {
				continue
			}
			if strings.Contains(code, "EvtCustomerStateChange") || strings.Contains(code, "evt.customer.stateChange") {
				users = append(users, path+":"+strconv.Itoa(i+1))
			}
		}
		return nil
	})
	require.NoError(t, err)
	return users
}

// repoRoot walks up from dir to the directory holding go.work, the root of the repository.
func repoRoot(dir string) (string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.work")); err == nil {
			return d, nil
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no go.work found above %s: the contract test must run from a full checkout of the repository", dir)
		}
	}
}

// customerManagementInternal returns the customer-management service's internal directory under the
// repository root above dir. It reads no working directory (TestMain changes it), and says plainly
// what is missing when the sources are not there, for example in a sparse checkout.
func customerManagementInternal(dir string) (string, error) {
	root, err := repoRoot(dir)
	if err != nil {
		return "", err
	}
	internal := filepath.Join(root, "services", "customer-management", "internal")
	if _, err := os.Stat(internal); err != nil {
		return "", fmt.Errorf("the customer-management sources are needed for this contract check but %s is missing "+
			"(a sparse or partial checkout?): CI must check out the whole repository: %w", internal, err)
	}
	return internal, nil
}

// evt.customer.stateChange is bound to q.account.payment and consumed (same handler as updated),
// but Customer Management only declares the key today. This test is the reminder for the day it
// starts publishing it: it fails, and whoever changes that must check that the event body is the
// customer entity this consumer reads (id, name, status; see "Following the customer" in
// docs/ARCHITECTURE.md), then update the expectation below. Dropping the binding needs the
// owner's say-so, so it stays.
//
// The test needs the customer-management sources, so it needs a full checkout of the repository
// (no sparse checkout in CI: .github/workflows/ci.yml checks out everything for the account-payment
// job). It finds them from this file's location, so TestMain's os.Chdir does not matter.
func TestCustomerManagementPublishesNoStateChangeYet(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "cannot locate this test file")
	internal, err := customerManagementInternal(filepath.Dir(file))
	require.NoError(t, err)

	users := customerStateChangeUsers(t, internal)
	require.Empty(t, users, "customer-management now references evt.customer.stateChange outside its constants: "+
		"it may publish it. Check the body matches what account-payment's HandleCustomerChanged reads, then "+
		"update this test and the 'Following the customer' section of services/account-payment/docs/ARCHITECTURE.md")
}

func TestCustomerContractGuardFailsLoudlyWithoutTheSources(t *testing.T) {
	_, err := repoRoot(t.TempDir())
	require.ErrorContains(t, err, "no go.work found")
	require.ErrorContains(t, err, "full checkout")

	sparse := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(sparse, "go.work"), nil, 0o600))
	_, err = customerManagementInternal(filepath.Join(sparse, "services", "account-payment"))
	require.ErrorContains(t, err, "customer-management sources are needed")
	require.ErrorContains(t, err, "sparse")

	full := filepath.Join(sparse, "services", "customer-management", "internal")
	require.NoError(t, os.MkdirAll(full, 0o750))
	got, err := customerManagementInternal(sparse)
	require.NoError(t, err)
	require.Equal(t, full, got)
}
