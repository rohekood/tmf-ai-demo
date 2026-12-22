package rabbitmq

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp091 "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/party-management/internal/domain"
)

// The party edit round trip: the client GETs a party and PUTs the returned body back unchanged.
// The stored attachment carries a legacy refId that the current rules reject, so the update only
// succeeds if the echo rule matches the real response shape (no url, with ownerId and timestamps).
func TestIntegration_UpdateParty_EchoesGetResponseWithLegacyRefID(t *testing.T) {
	const legacyRef = "javascript:alert(1)"
	for _, typ := range []domain.PartyType{domain.PartyTypeIndividual, domain.PartyTypeOrganization} {
		t.Run(string(typ), func(t *testing.T) {
			suite := setupTestSuite(t)
			ctx := context.Background()
			id := "int-roundtrip-" + string(typ)
			attID := uuid.New().String()
			base := domain.Party{
				ID: id, Type: typ, Status: "Initialized", CreatedAt: time.Now(), UpdatedAt: time.Now(),
				Attachments: []domain.Attachment{{
					ID: attID, OwnerID: id, Name: "legacy.pdf", MimeType: "application/pdf",
					AttachmentType: "Document", RefType: "S3", RefID: legacyRef,
					CreatedAt: time.Now(), UpdatedAt: time.Now(),
				}},
			}
			if typ == domain.PartyTypeIndividual {
				require.NoError(t, suite.Repo.CreateIndividual(ctx, &domain.Individual{Party: base, GivenName: "Round", FamilyName: "Trip"}))
			} else {
				require.NoError(t, suite.Repo.CreateOrganization(ctx, &domain.Organization{Party: base, TradingName: "RoundTrip Ltd", IsLegalEntity: true}))
			}

			// GET: the real RPC reply body.
			replyQueue, err := suite.channel.QueueDeclare("", false, true, true, false, nil)
			require.NoError(t, err)
			replies, err := suite.channel.Consume(replyQueue.Name, "", true, false, false, false, nil)
			require.NoError(t, err)
			getBody, _ := json.Marshal(map[string]any{"id": id})
			require.NoError(t, suite.Handlers.HandleGetParty(ctx, amqp091.Delivery{Body: getBody, ReplyTo: replyQueue.Name, CorrelationId: "rt-get"}))
			var got []byte
			select {
			case r := <-replies:
				got = r.Body
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for GET reply")
			}

			var resp map[string]any
			require.NoError(t, json.Unmarshal(got, &resp))
			atts, ok := resp["attachments"].([]any)
			require.True(t, ok, "reply carries attachments")
			require.Len(t, atts, 1)
			att := atts[0].(map[string]any)
			assert.Equal(t, legacyRef, att["refId"])
			assert.Equal(t, "Document", att["attachmentType"])
			assert.NotContains(t, att, "url")

			// Sanity: the same payload with a changed refId is rejected.
			att["refId"] = "javascript:alert(2)"
			changed, _ := json.Marshal(resp)
			assert.ErrorIs(t, suite.Handlers.HandleUpdateParty(ctx, amqp091.Delivery{Body: changed}), domain.ErrInvalidAttachmentRef)

			// PUT: the unchanged GET body.
			require.NoError(t, suite.Handlers.HandleUpdateParty(ctx, amqp091.Delivery{Body: got}))

			saved, err := suite.Repo.GetParty(ctx, id)
			require.NoError(t, err)
			require.Len(t, saved.Attachments, 1)
			assert.Equal(t, legacyRef, saved.Attachments[0].RefID)
			assert.Equal(t, attID, saved.Attachments[0].ID)
		})
	}
}
