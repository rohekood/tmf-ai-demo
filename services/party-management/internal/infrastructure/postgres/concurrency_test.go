package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expected reports whether err is an outcome a caller can handle: success, not found (the party
// was deleted first), the party is erased (an update that lost the race to the erase meets the
// tombstone) or an invalid payload (a lost race on a content id). Anything else is a 500-class
// failure (deadlock, serialization, key violation).
func expected(err error) bool {
	return err == nil || errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrPartyErased) || errors.Is(err, domain.ErrInvalidPayload)
}

// runParallel starts every fn at once and returns their errors in order.
func runParallel(fns ...func() error) []error {
	errs := make([]error, len(fns))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = fn()
		}()
	}
	close(start)
	wg.Wait()
	return errs
}

func withContent(id string, data string) []domain.Attachment {
	return []domain.Attachment{{ID: id, Name: "a.txt", MimeType: "text/plain", ContentData: []byte(data)}}
}

// Two updates of the same party race on the party row lock: both must succeed, and the stored
// attachments are exactly one writer's set, never a mix.
func TestConcurrency_ParallelUpdatesOfSameParty(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	for round := range 10 {
		ind := newInd(fmt.Sprintf("cc-upd-%d", round))
		ind.Attachments = nil
		require.NoError(t, repo.CreateIndividual(ctx, ind))

		a, b := *ind, *ind
		a.ContactMediums = nil
		b.ContactMediums = nil
		a.GivenName, b.GivenName = "A", "B"
		a.Attachments = withContent(uuid.NewString(), "bytes-a")
		b.Attachments = withContent(uuid.NewString(), "bytes-b")

		errs := runParallel(
			func() error { return repo.UpdateIndividual(ctx, &a) },
			func() error { return repo.UpdateIndividual(ctx, &b) },
		)
		for _, err := range errs {
			require.NoError(t, err)
		}

		got, err := repo.GetIndividual(ctx, ind.ID)
		require.NoError(t, err)
		require.Len(t, got.Attachments, 1, "the replace is atomic: one writer's attachments")
		assert.Contains(t, []string{"A", "B"}, got.GivenName)
		want := map[string]string{"A": "bytes-a", "B": "bytes-b"}[got.GivenName]
		assert.Equal(t, want, string(got.Attachments[0].ContentData), "name and bytes come from the same writer")
		assert.Equal(t, int64(1), contentRows(t, ind.ID), "no leftover content of the other writer")
	}
}

// An update racing DeleteParty ends either way without a server error, and nothing of the party
// is left behind when the delete wins.
func TestConcurrency_UpdateRacingDelete(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	for round := range 10 {
		ind := newInd(fmt.Sprintf("cc-del-%d", round))
		require.NoError(t, repo.CreateIndividual(ctx, ind))
		upd := *ind
		upd.ContactMediums = nil
		upd.Attachments = withContent(uuid.NewString(), "late")

		errs := runParallel(
			func() error { return repo.UpdateIndividual(ctx, &upd) },
			func() error { return repo.DeleteParty(ctx, ind.ID) },
		)
		for _, err := range errs {
			require.True(t, expected(err), "unexpected error: %v", err)
		}
		require.NoError(t, errs[1], "the delete always finds the party")

		_, err := repo.GetIndividual(ctx, ind.ID)
		assert.ErrorIs(t, err, domain.ErrNotFound)
		assert.Zero(t, contentRows(t, ind.ID), "no content outlives the party")
		var orphans int64
		require.NoError(t, db.Raw("SELECT count(*) FROM party_attachments WHERE owner_id = ?", ind.ID).Scan(&orphans).Error)
		assert.Zero(t, orphans)
	}
}

// Two parties upsert the same content id at once: at most one owns it, nobody errors with a
// server error, and neither can read the other's bytes.
func TestConcurrency_TwoPartiesSameContentID(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	for round := range 10 {
		first, second := newInd(fmt.Sprintf("cc-same-a-%d", round)), newOrg(fmt.Sprintf("cc-same-b-%d", round))
		first.Attachments, second.Attachments = nil, nil
		require.NoError(t, repo.CreateIndividual(ctx, first))
		require.NoError(t, repo.CreateOrganization(ctx, second))

		shared := uuid.NewString()
		first.ContactMediums, second.ContactMediums = nil, nil
		first.Attachments = withContent(shared, "bytes-first")
		second.Attachments = withContent(shared, "bytes-second")

		errs := runParallel(
			func() error { return repo.UpdateIndividual(ctx, first) },
			func() error { return repo.UpdateOrganization(ctx, second) },
		)
		for _, err := range errs {
			require.True(t, expected(err), "unexpected error: %v", err)
			if err != nil {
				assert.NotContains(t, err.Error(), shared, "the error does not echo the id")
			}
		}
		require.True(t, errs[0] == nil || errs[1] == nil, "at least one writer wins")

		var owner string
		var data []byte
		require.NoError(t, db.Raw("SELECT party_id, data FROM attachment_contents WHERE id = ?", shared).Row().Scan(&owner, &data))
		switch owner {
		case first.ID:
			assert.Equal(t, "bytes-first", string(data))
		case second.ID:
			assert.Equal(t, "bytes-second", string(data))
		default:
			t.Fatalf("content owned by %q", owner)
		}

		gotFirst, err := repo.GetIndividual(ctx, first.ID)
		require.NoError(t, err)
		gotSecond, err := repo.GetOrganization(ctx, second.ID)
		require.NoError(t, err)
		for _, g := range []struct {
			name  string
			atts  []domain.Attachment
			bytes string
		}{{"first", gotFirst.Attachments, "bytes-first"}, {"second", gotSecond.Attachments, "bytes-second"}} {
			for _, a := range g.atts {
				assert.True(t, len(a.ContentData) == 0 || string(a.ContentData) == g.bytes, "%s reads only its own bytes", g.name)
			}
		}
	}
}

// Updates of two different parties that send the same new client-chosen ids in opposite order
// must not deadlock (SQLSTATE 40P01): rows are written in id order. Many ids per writer make
// the interleaving, and so the old failure, near certain. The losing party either keeps the id
// or gets a regenerated one (or a generic invalid payload); never a server error.
func TestConcurrency_OppositeOrderSameIDs(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	const ids = 8
	for round := range 15 {
		first, second := newInd(fmt.Sprintf("cc-opp-a-%d", round)), newOrg(fmt.Sprintf("cc-opp-b-%d", round))
		first.Attachments, second.Attachments = nil, nil
		require.NoError(t, repo.CreateIndividual(ctx, first))
		require.NoError(t, repo.CreateOrganization(ctx, second))

		shared := make([]string, ids)
		for i := range shared {
			shared[i] = uuid.NewString()
		}
		first.ContactMediums, second.ContactMediums = nil, nil
		for i := range ids {
			first.Attachments = append(first.Attachments, withContent(shared[i], "first-"+shared[i])...)
			second.Attachments = append(second.Attachments, withContent(shared[ids-1-i], "second-"+shared[ids-1-i])...)
		}

		errs := runParallel(
			func() error { return repo.UpdateIndividual(ctx, first) },
			func() error { return repo.UpdateOrganization(ctx, second) },
		)
		for _, err := range errs {
			require.True(t, expected(err), "round %d: unexpected error: %v", round, err)
		}

		// Whoever committed has all of its attachments, with its own bytes.
		for _, c := range []struct {
			err   error
			count int
			read  func() ([]domain.Attachment, error)
			tag   string
		}{
			{errs[0], ids, func() ([]domain.Attachment, error) {
				g, err := repo.GetIndividual(ctx, first.ID)
				return g.Attachments, err
			}, "first-"},
			{errs[1], ids, func() ([]domain.Attachment, error) {
				g, err := repo.GetOrganization(ctx, second.ID)
				return g.Attachments, err
			}, "second-"},
		} {
			if c.err != nil {
				continue
			}
			atts, err := c.read()
			require.NoError(t, err)
			require.Len(t, atts, c.count)
			// The id of an attachment may have been regenerated (the id was taken by the other
			// party when this transaction looked), while its bytes are the ones sent for the
			// original id. So the stored bytes are compared as a set with what this writer sent
			// ("<tag><sent id>"), not attachment by attachment with the stored id.
			sent := make([]string, ids)
			for i := range sent {
				if c.tag == "first-" {
					sent[i] = c.tag + shared[i]
				} else {
					sent[i] = c.tag + shared[ids-1-i]
				}
			}
			stored := make([]string, 0, len(atts))
			for _, a := range atts {
				stored = append(stored, string(a.ContentData))
			}
			assert.ElementsMatch(t, sent, stored, "exactly the bytes this writer sent, none of the other writer's")
		}
	}
}

// childRowSets fills every child table written through replaceRows with n rows whose ids are
// ids[order[i]]; the rows of two parties differ only in that order.
func childRowSets(p *domain.Party, ids []string, reverse bool) {
	p.ContactMediums, p.Identifications, p.RelatedParties = nil, nil, nil
	p.Characteristics, p.ExternalReferences, p.TaxExemptions = nil, nil, nil
	now := time.Now()
	for i := range ids {
		id := ids[i]
		if reverse {
			id = ids[len(ids)-1-i]
		}
		p.ContactMediums = append(p.ContactMediums, domain.ContactMedium{ID: id, MediumType: "email", Value: p.ID + "-" + id + "@example.com", ValidForStart: now})
		p.Identifications = append(p.Identifications, domain.Identification{ID: id, IdentificationType: "passport", IdentificationID: "P-" + p.ID, IssuingDate: now, ValidForStart: now})
		p.RelatedParties = append(p.RelatedParties, domain.RelatedParty{ID: id, RelatedPartyID: "other", RelatedPartyName: "Other", Role: "parent", ValidForStart: now})
		p.Characteristics = append(p.Characteristics, domain.PartyCharacteristic{ID: id, Name: "region", Value: "EU"})
		p.ExternalReferences = append(p.ExternalReferences, domain.ExternalReference{ID: id, ExternalSystemID: "crm", ExternalReferenceID: "X-" + p.ID})
		p.TaxExemptions = append(p.TaxExemptions, domain.TaxExemption{ID: id, CertificateNumber: "C-" + p.ID, IssuingJurisdiction: "DE", ValidForStart: now})
	}
}

// expectedChildWrite is expected plus a primary-key violation: the loser of a race on a
// client-chosen child id is rejected (the transport maps it to a conflict reply). A deadlock
// (SQLSTATE 40P01) is still a failure.
func expectedChildWrite(err error) bool {
	var pgErr *pgconn.PgError
	return expected(err) || (errors.As(err, &pgErr) && pgErr.Code == "23505")
}

// Two parties send the same new client-chosen ids in opposite order for every child table
// (contact mediums, identifications, related parties, characteristics, external references,
// tax exemptions). Rows are inserted in id order, so they wait on each other one way only: no
// deadlock, and the caller's own slices keep their order.
func TestConcurrency_OppositeOrderSameChildIDs(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	const ids = 8
	for round := range 15 {
		first, second := newInd(fmt.Sprintf("cc-child-a-%d", round)), newOrg(fmt.Sprintf("cc-child-b-%d", round))
		require.NoError(t, repo.CreateIndividual(ctx, first))
		require.NoError(t, repo.CreateOrganization(ctx, second))

		shared := make([]string, ids)
		for i := range shared {
			shared[i] = uuid.NewString()
		}
		childRowSets(&first.Party, shared, false)
		childRowSets(&second.Party, shared, true)

		errs := runParallel(
			func() error { return repo.UpdateIndividual(ctx, first) },
			func() error { return repo.UpdateOrganization(ctx, second) },
		)
		for _, err := range errs {
			require.True(t, expectedChildWrite(err), "round %d: unexpected error: %v", round, err)
		}
		require.True(t, errs[0] == nil || errs[1] == nil, "round %d: at least one writer wins", round)

		// The callers' slices keep their order (the sorting works on a copy). An id the other
		// party had already committed is regenerated, so a slot holds its own id or a fresh one.
		for i := range ids {
			if got := first.ContactMediums[i].ID; slices.Contains(shared, got) {
				require.Equal(t, shared[i], got)
			}
			if got := second.TaxExemptions[i].ID; slices.Contains(shared, got) {
				require.Equal(t, shared[ids-1-i], got)
			}
		}
		// Whoever committed has all of its rows.
		for i, c := range []struct {
			err   error
			party string
		}{{errs[0], first.ID}, {errs[1], second.ID}} {
			if c.err != nil {
				continue
			}
			for _, table := range []string{"party_contact_mediums", "identifications", "related_parties",
				"party_characteristics", "external_references", "party_tax_exemptions"} {
				var n int64
				require.NoError(t, db.Table(table).Where("party_id = ?", c.party).Count(&n).Error)
				assert.EqualValues(t, ids, n, "writer %d, %s", i, table)
			}
		}
	}
}
