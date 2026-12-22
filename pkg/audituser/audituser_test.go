package audituser_test

import (
	"context"
	"testing"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"

	"github.com/stretchr/testify/assert"
)

func TestSystemUser(t *testing.T) {
	assert.Equal(t, "system.pocv", audituser.SystemUser("pocv"))
}

func TestFromContext(t *testing.T) {
	bg := context.Background()
	tests := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"none", bg, "fb"},
		{"typed user id", context.WithValue(bg, rabbitmq.ContextKeyUserID, "u1"), "u1"},
		{"raw X-User-ID", context.WithValue(bg, rabbitmq.Key(rabbitmq.HeaderUserID), "u2"), "u2"},
		{"typed user", context.WithValue(bg, rabbitmq.ContextKeyUser, "u3"), "u3"},
		{"raw user", context.WithValue(bg, rabbitmq.Key(rabbitmq.HeaderUser), "u4"), "u4"},
		{"empty skipped", context.WithValue(context.WithValue(bg, rabbitmq.ContextKeyUserID, ""), rabbitmq.ContextKeyUser, "u3"), "u3"},
		{"non-string skipped", context.WithValue(bg, rabbitmq.ContextKeyUserID, 5), "fb"},
		{"user id beats user", context.WithValue(context.WithValue(bg, rabbitmq.ContextKeyUser, "u3"), rabbitmq.ContextKeyUserID, "u1"), "u1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, audituser.FromContext(tc.ctx, "fb"))
		})
	}
}
