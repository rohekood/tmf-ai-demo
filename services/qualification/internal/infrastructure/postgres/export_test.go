package postgres

// SetFetchSQL lets tests substitute the fetch query to exercise error paths.
func (w *OutboxWorker) SetFetchSQL(q string) { w.fetchSQL = q }

// FetchPendingSQL exposes the production query so tests can assert on it.
const FetchPendingSQL = fetchPendingSQL
