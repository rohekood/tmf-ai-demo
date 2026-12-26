package handler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/handler"
	"tmf/services/shopping-cart/internal/adapter/rpc"
	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/stretchr/testify/assert"
)

type fakeReporter struct {
	got []ports.AddFailure
	ctx context.Context
	err error
}

func (r *fakeReporter) ReportAddFailed(ctx context.Context, f ports.AddFailure) error {
	r.ctx = ctx
	r.got = append(r.got, f)
	return r.err
}

const addPayload = `{"cartId":"c1","offeringId":"o1","quantity":2,"customerId":"x"}`

func TestAddFailureHook_ReasonPerError(t *testing.T) {
	cases := map[string]struct {
		err  error
		want string
	}{
		"price not synced":    {fmt.Errorf("w: %w", ports.ErrPriceNotSynced), ports.AddFailedPriceNotSynced},
		"session expired":     {rabbitmq.Permanent(fmt.Errorf("w: %w", rpc.ErrSessionUnavailable)), ports.AddFailedSessionExpired},
		"session malformed":   {fmt.Errorf("w: %w", rpc.ErrSessionMalformed), ports.AddFailedQualificationFault},
		"not in session":      {rabbitmq.Permanent(fmt.Errorf("%w: o1", ports.ErrOfferingNotInSession)), ports.AddFailedOfferingNotInSession},
		"not eligible":        {rabbitmq.Permanent(fmt.Errorf("%w: o1", ports.ErrOfferingNotEligible)), ports.AddFailedOfferingNotEligible},
		"no verdict":          {fmt.Errorf("w: %w", ports.ErrConfiguratorUnavailable), ports.AddFailedConfiguratorDown},
		"anything else":       {errors.New("boom"), ports.AddFailedGeneric},
		"validation (no err)": {rabbitmq.Permanent(errors.New("quantity must be positive")), ports.AddFailedGeneric},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rep := &fakeReporter{}
			ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")

			handler.NewAddFailureHook(rep)(ctx, rabbitmq.CmdCartItemAdd, []byte(addPayload), tc.err)

			assert.Equal(t, []ports.AddFailure{{CartID: "c1", OfferingID: "o1", Quantity: 2, Reason: tc.want}}, rep.got)
			assert.Equal(t, "alice", rep.ctx.Value(rabbitmq.ContextKeyUserID), "the user of the command is passed on")
		})
	}
}

func TestAddFailureHook_RefusedConfigurationCarriesTheViolationMessages(t *testing.T) {
	rep := &fakeReporter{}
	cause := rabbitmq.Permanent(&ports.ConfigurationInvalidError{Violations: []ports.ConfigurationViolation{
		{Code: "INCOMPATIBLE_OFFERINGS", Message: "A excludes B."}, {Code: "DEPENDENCY_MISSING", Message: "C needs D."}}})

	handler.NewAddFailureHook(rep)(context.Background(), rabbitmq.CmdCartItemAdd, []byte(addPayload), cause)

	assert.Equal(t, []ports.AddFailure{{CartID: "c1", OfferingID: "o1", Quantity: 2, Reason: ports.AddFailedConfigInvalid, Detail: "A excludes B. C needs D."}}, rep.got)
}

func TestAddFailureHook_IgnoresOtherCommands(t *testing.T) {
	rep := &fakeReporter{}

	handler.NewAddFailureHook(rep)(context.Background(), rabbitmq.CmdCartItemRemove, []byte(`{"cartId":"c1","itemId":"i"}`), errors.New("boom"))
	handler.NewAddFailureHook(rep)(context.Background(), rabbitmq.CmdCartPriceUpdate, []byte(`{}`), errors.New("boom"))

	assert.Empty(t, rep.got)
}

func TestAddFailureHook_UnusablePayloadIsLoggedNotReported(t *testing.T) {
	for name, payload := range map[string]string{"not json": `{`, "no cart": `{"offeringId":"o"}`, "no offering": `{"cartId":"c"}`} {
		t.Run(name, func(t *testing.T) {
			rep := &fakeReporter{}
			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(old)

			handler.NewAddFailureHook(rep)(context.Background(), rabbitmq.CmdCartItemAdd, []byte(payload), errors.New("boom"))

			assert.Empty(t, rep.got)
			assert.Contains(t, buf.String(), "not reported")
		})
	}
}

func TestAddFailureHook_ReporterErrorIsLogged(t *testing.T) {
	rep := &fakeReporter{err: errors.New("db down")}
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	handler.NewAddFailureHook(rep)(context.Background(), rabbitmq.CmdCartItemAdd, []byte(addPayload), errors.New("boom"))

	assert.Contains(t, buf.String(), "db down")
}
