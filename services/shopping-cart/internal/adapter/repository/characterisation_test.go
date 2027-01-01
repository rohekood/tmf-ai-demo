package repository_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Characterisation tests pin the persisted shape of the shopping-cart aggregate
// (tables, columns, audit user, prices, items, outbox) so the domain/persistence
// split cannot change behaviour.

func TestCharacterisation_SchemaColumns(t *testing.T) {
	db := setupDB(t)

	want := map[string][]string{
		"carts": {
			"id:uuid:NO", "customer_id:uuid:YES", "status:character varying:NO",
			"version:integer:NO", "total_price_amount:numeric:YES",
			"total_price_currency:character:YES", "valid_for_end:timestamp without time zone:YES",
			"created_at:timestamp without time zone:YES", "updated_at:timestamp without time zone:YES",
			"total_net_amount:numeric:NO", "total_tax_amount:numeric:NO", "tax_rate:numeric:NO", // 000004
			"total_one_time_amount:numeric:NO", "total_one_time_net_amount:numeric:NO", // 000005
			"total_one_time_tax_amount:numeric:NO", "one_time_tax_rate:numeric:NO",
		},
		"cart_items": {
			"id:uuid:NO", "cart_id:uuid:NO", "offering_id:uuid:NO", "quantity:integer:NO",
			"product_config:jsonb:YES", "unit_amount:numeric:YES", "currency:character:YES",
			"created_at:timestamp without time zone:YES",
			"one_time_unit_amount:numeric:NO", "one_time_tax_rate:numeric:NO", // 000005
			"one_time_net_amount:numeric:NO", "one_time_tax_amount:numeric:NO",
			"tax_rate:numeric:YES",        // 000006
			"price_alterations:jsonb:YES", // 000011
		},
		"outbox_events": {
			"id:uuid:NO", "topic:character varying:NO", "payload:jsonb:NO",
			"status:character varying:YES", "created_at:timestamp without time zone:YES",
			"headers:jsonb:YES",
		},
		"product_prices": {
			"id:uuid:NO", "unit_amount:numeric:YES", "currency:character:YES",
			"updated_at:timestamp without time zone:YES",
		},
	}

	for table, cols := range want {
		var got []string
		rows, err := db.Raw(`SELECT column_name || ':' || data_type || ':' || is_nullable
			FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = ? ORDER BY ordinal_position`, table).Rows()
		require.NoError(t, err)
		for rows.Next() {
			var s string
			require.NoError(t, rows.Scan(&s))
			got = append(got, s)
		}
		require.NoError(t, rows.Close())
		assert.Equal(t, cols, got, "columns of %s", table)
	}
}

func TestCharacterisation_CartRoundTripAuditAndOutbox(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)

	cartID := uuid.New().String()
	customerID := uuid.New().String()
	item1, item2 := uuid.New().String(), uuid.New().String()
	offering := uuid.New().String()
	eventID := uuid.New().String()
	validEnd := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")

	cart := &domain.Cart{
		ID: cartID, CustomerID: customerID, Status: domain.CartStatusPricing, Version: 3,
		TotalPriceAmount: 125.5, TotalPriceCurrency: "EUR", ValidForEnd: validEnd,
		Items: []domain.CartItem{
			{ID: item1, CartID: cartID, OfferingID: offering, Quantity: 2, UnitAmount: 50.25,
				Currency: "EUR", ProductConfig: map[string]string{"color": "red", "size": "L"}},
			{ID: item2, CartID: cartID, OfferingID: offering, Quantity: 1, UnitAmount: 25,
				Currency: "EUR"},
		},
	}
	events := []domain.OutboxEvent{{
		ID: eventID, Topic: "cart.updated", Payload: []byte(`{"cartId":"x"}`),
		Status: "PENDING", CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}}
	require.NoError(t, repo.Save(ctx, cart, events))

	got, err := repo.Get(ctx, cartID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, cartID, got.ID)
	assert.Equal(t, customerID, got.CustomerID)
	assert.Equal(t, domain.CartStatusPricing, got.Status)
	assert.Equal(t, 3, got.Version)
	assert.Equal(t, 125.5, got.TotalPriceAmount)
	assert.Equal(t, "EUR", got.TotalPriceCurrency)
	assert.True(t, validEnd.Equal(got.ValidForEnd))
	assert.Zero(t, got.TotalPrice, "TotalPrice is not persisted")
	require.Len(t, got.Items, 2)
	byID := map[string]domain.CartItem{}
	for _, it := range got.Items {
		byID[it.ID] = it
	}
	assert.Equal(t, 2, byID[item1].Quantity)
	assert.Equal(t, 50.25, byID[item1].UnitAmount)
	assert.Zero(t, byID[item1].UnitPrice, "UnitPrice is not persisted")
	assert.Equal(t, cartID, byID[item1].CartID)
	assert.Equal(t, offering, byID[item1].OfferingID)
	assert.Equal(t, map[string]string{"color": "red", "size": "L"}, byID[item1].ProductConfig)
	assert.Empty(t, byID[item2].ProductConfig)

	// Raw storage: product_config is JSON, timestamps defaulted by the DB.
	var cfg string
	require.NoError(t, db.Raw("SELECT product_config::text FROM cart_items WHERE id = ?", item1).Scan(&cfg).Error)
	assert.JSONEq(t, `{"color":"red","size":"L"}`, cfg)
	var createdNull int
	require.NoError(t, db.Raw("SELECT count(*) FROM carts WHERE id = ? AND created_at IS NOT NULL", cartID).Scan(&createdNull).Error)
	assert.Equal(t, 1, createdNull)

	// Outbox row.
	var topic, status, payload string
	require.NoError(t, db.Raw("SELECT topic FROM outbox_events WHERE id = ?", eventID).Scan(&topic).Error)
	require.NoError(t, db.Raw("SELECT status FROM outbox_events WHERE id = ?", eventID).Scan(&status).Error)
	require.NoError(t, db.Raw("SELECT payload::text FROM outbox_events WHERE id = ?", eventID).Scan(&payload).Error)
	assert.Equal(t, "cart.updated", topic)
	assert.Equal(t, "PENDING", status)
	assert.JSONEq(t, `{"cartId":"x"}`, payload)

	// Audit: every write ran under the X-User-ID carried by the typed context key.
	for _, tbl := range []string{"carts", "cart_items"} {
		var users []string
		require.NoError(t, db.Raw(fmt.Sprintf(`SELECT DISTINCT user_name FROM audit.logged_actions
			WHERE table_name = '%s' AND (new_data->>'id' IN (?, ?, ?))`, tbl), cartID, item1, item2).Scan(&users).Error)
		assert.Equal(t, []string{"alice"}, users, tbl)
	}

	// Re-save replaces the items and leaves a single cart row; no customer -> NULL.
	cart.CustomerID = ""
	cart.Items = cart.Items[:1]
	require.NoError(t, repo.Save(context.Background(), cart, nil))
	got, err = repo.Get(context.Background(), cartID)
	require.NoError(t, err)
	assert.Equal(t, "", got.CustomerID)
	assert.Len(t, got.Items, 1)
	var nullCust int
	require.NoError(t, db.Raw("SELECT count(*) FROM carts WHERE id = ? AND customer_id IS NULL", cartID).Scan(&nullCust).Error)
	assert.Equal(t, 1, nullCust)
	var sysUsers []string
	require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions
		WHERE table_name = 'carts' AND action = 'U' AND new_data->>'id' = ?
		AND original_data->>'customer_id' IS NOT NULL`, cartID).Scan(&sysUsers).Error)
	assert.Equal(t, []string{"system.shopping-cart"}, sysUsers, "missing user falls back to the service system user")
}

func TestCharacterisation_PriceRoundTripAudit(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	id := uuid.New().String()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")
	ts := time.Now().UTC().Truncate(time.Microsecond)

	require.NoError(t, repo.UpsertPrice(ctx, &domain.ProductPrice{ID: id, UnitAmount: 9.99, Currency: "USD", UpdatedAt: ts}))
	got, err := repo.GetPrice(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, id, got.ID)
	assert.Equal(t, 9.99, got.UnitAmount)
	assert.Equal(t, "USD", got.Currency)
	assert.True(t, ts.Equal(got.UpdatedAt))

	var users []string
	require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions
		WHERE table_name = 'product_prices' AND new_data->>'id' = ?`, id).Scan(&users).Error)
	assert.Equal(t, []string{"bob"}, users)
}
