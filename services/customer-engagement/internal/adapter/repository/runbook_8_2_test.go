package repository_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The poison-lot runbook of docs/ARCHITECTURE.md section 8.2 is run here as written: the test reads
// its sql block out of the document, so an edit that breaks it, or a schema change that does, fails.

// poisonBlock returns the fix script of section 8.2.
func poisonBlock(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(runbookDoc)
	require.NoError(t, err)
	doc := string(raw)
	start := strings.Index(doc, "### 8.2 ")
	require.GreaterOrEqual(t, start, 0, "section 8.2 not found")
	end := strings.Index(doc[start:], "\n## ")
	require.Greater(t, end, 0)
	var blocks []string
	var cur []string
	in := false
	for _, line := range strings.Split(doc[start:start+end], "\n") {
		switch trimmed := strings.TrimSpace(line); {
		case !in && trimmed == "```sql":
			in, cur = true, nil
		case in && trimmed == "```":
			in = false
			if block := strings.Join(cur, "\n"); strings.Contains(block, ":finish;") {
				blocks = append(blocks, block)
			}
		case in:
			cur = append(cur, strings.TrimPrefix(line, "   "))
		}
	}
	require.Len(t, blocks, 1, "section 8.2 must hold exactly one sql block containing \":finish;\"")
	return blocks[0]
}

func poisonScript(t *testing.T, lot, finish string) string {
	t.Helper()
	return psqlVars(poisonBlock(t), map[string]string{"lot": lot}, map[string]string{"finish": finish})
}

// poisonLot builds what 8.1 leaves behind: a lot of 10 of which 5 were redeemed and 5 forfeited by
// the expiry row, then the redemption removed and its 5 points given back to the forfeited lot (the
// balance recomputed from the ledger), which Expire cannot forfeit.
func poisonLot(t *testing.T, e *ledgerEnv) (lot string, order string) {
	t.Helper()
	due := t0.AddDate(0, 0, 30)
	order = e.accrue("c1", 10, t0, &due)
	lot = e.lot(order).ID
	applied, err := e.redeem("c1", 5, "ref", t0.Add(time.Hour))
	require.NoError(t, err)
	require.True(t, applied)
	taken, err := e.expire(lot, due.Add(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 5, taken)
	require.NoError(t, e.db.Exec(`DELETE FROM loyalty_transactions WHERE type = 'redemption'`).Error)
	require.NoError(t, e.db.Exec(`UPDATE loyalty_transactions SET remaining = 5 WHERE id = ?`, lot).Error)
	require.NoError(t, e.db.Exec(`UPDATE loyalty_accounts SET balance = 5 WHERE customer_id = 'c1'`).Error)
	e.assertConsistent("c1")
	_, err = e.expire(lot, due.Add(2*time.Hour))
	require.Error(t, err, "the lot is poison")
	return lot, order
}

func TestRunbook82_FixScriptForfeitsThePoisonLotIntoItsExpiryRow(t *testing.T) {
	e := newLedger(t)
	lot, order := poisonLot(t, e)
	due := t0.AddDate(0, 0, 30)

	require.NoError(t, runScript(t, e.db, poisonScript(t, lot, "ROLLBACK")))
	assert.EqualValues(t, 5, e.lot(order).Remaining, "the rehearsal changes nothing")
	assert.EqualValues(t, 5, e.balance("c1"))

	require.NoError(t, runScript(t, e.db, poisonScript(t, lot, "COMMIT")))
	assert.EqualValues(t, 0, e.lot(order).Remaining)
	assert.EqualValues(t, 0, e.balance("c1"))
	var expiry int64
	require.NoError(t, e.db.Raw(`SELECT points FROM loyalty_transactions WHERE type = 'expiry' AND order_id = ?`, order).Scan(&expiry).Error)
	assert.EqualValues(t, -10, expiry, "the order's one expiry row holds the whole lot")
	assert.EqualValues(t, 1, scalar(t, e.db, `SELECT count(*) FROM loyalty_transactions WHERE type = 'expiry'`))
	e.assertConsistent("c1")

	lots, err := e.repo.DueLots(context.Background(), due.Add(3*time.Hour), 10, nil)
	require.NoError(t, err)
	assert.Empty(t, lots, "the sweep no longer sees the lot")
}

func TestRunbook82_FixScriptRefusesWhatIsNotAPoisonLot(t *testing.T) {
	e := newLedger(t)
	poison, _ := poisonLot(t, e)
	due := t0.AddDate(0, 0, 30)
	healthyOrder := e.accrue("c2", 4, t0, &due)
	healthy := e.lot(healthyOrder).ID
	before := e.balance("c1")

	err := runScript(t, e.db, poisonScript(t, healthy, "COMMIT"))
	require.Error(t, err)
	assert.ErrorContains(t, err, "not an accrual with points left and an expiry row")
	assert.EqualValues(t, 4, e.lot(healthyOrder).Remaining)

	err = runScript(t, e.db, poisonScript(t, "00000000-0000-0000-0000-000000000000", "COMMIT"))
	assert.ErrorContains(t, err, "not an accrual with points left and an expiry row")

	// A lot with nothing left is not poison.
	require.NoError(t, e.db.Exec(`UPDATE loyalty_transactions SET remaining = 0 WHERE id = ?`, poison).Error)
	err = runScript(t, e.db, poisonScript(t, poison, "COMMIT"))
	assert.ErrorContains(t, err, "not an accrual with points left and an expiry row")
	assert.Equal(t, before, e.balance("c1"))
}

func TestRunbook82_FixScriptRefusesACustomerWithoutOneAccountRow(t *testing.T) {
	e := newLedger(t)
	lot, order := poisonLot(t, e)
	require.NoError(t, e.db.Exec(`DELETE FROM loyalty_accounts WHERE customer_id = 'c1'`).Error)

	err := runScript(t, e.db, poisonScript(t, lot, "COMMIT"))
	require.Error(t, err)
	assert.ErrorContains(t, err, "expected one account row, changed 0")
	assert.EqualValues(t, 5, e.lot(order).Remaining, "nothing committed")
}

func TestRunbook82_FixScriptRefusesABalanceThatIsNotTheLedgerSum(t *testing.T) {
	e := newLedger(t)
	lot, order := poisonLot(t, e)
	require.NoError(t, e.db.Exec(`UPDATE loyalty_accounts SET balance = 9 WHERE customer_id = 'c1'`).Error)

	err := runScript(t, e.db, poisonScript(t, lot, "COMMIT"))
	require.Error(t, err)
	assert.ErrorContains(t, err, "the balance is not the ledger sum")
	assert.EqualValues(t, 5, e.lot(order).Remaining, "nothing committed")
}
