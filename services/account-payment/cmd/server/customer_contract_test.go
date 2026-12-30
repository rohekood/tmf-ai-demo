package main

import (
	"io/fs"
	"os"
	"path/filepath"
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

// evt.customer.stateChange is bound to q.account.payment and consumed (same handler as updated),
// but Customer Management only declares the key today. This test is the reminder for the day it
// starts publishing it: it fails, and whoever changes that must check that the event body is the
// customer entity this consumer reads (id, name, status; see "Following the customer" in
// docs/ARCHITECTURE.md), then update the expectation below. Dropping the binding needs the
// owner's say-so, so it stays.
func TestCustomerManagementPublishesNoStateChangeYet(t *testing.T) {
	root := filepath.Join("..", "..", "services", "customer-management")
	_, err := os.Stat(root)
	require.NoError(t, err, "the customer-management sources are needed for this contract check")

	users := customerStateChangeUsers(t, filepath.Join(root, "internal"))
	require.Empty(t, users, "customer-management now references evt.customer.stateChange outside its constants: "+
		"it may publish it. Check the body matches what account-payment's HandleCustomerChanged reads, then "+
		"update this test and the 'Following the customer' section of services/account-payment/docs/ARCHITECTURE.md")
}
