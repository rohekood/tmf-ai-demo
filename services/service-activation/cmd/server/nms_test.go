package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gponTemplate = `{"RFS_GPON":{"profile":"gpon-residential","parameters":{"vlan":"vlanId"}}}`

func templatesFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "templates.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestNewNetwork_ChoosesTheAdapterByConfiguration(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	good := map[string]string{"SERVICE_ACTIVATION_NMS_URL": "https://nms.example", "SERVICE_ACTIVATION_NMS_TEMPLATES_FILE": templatesFile(t, gponTemplate)}

	n, tester, err := newNetwork(env(nil))
	require.NoError(t, err)
	assert.IsType(t, n, tester)
	assert.Contains(t, typeName(n), "Mock", "no URL: the mock")

	n, _, err = newNetwork(env(good))
	require.NoError(t, err)
	assert.Contains(t, typeName(n), "HTTP")

	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for key, val := range good {
			m[key] = val
		}
		m[k] = v
		return m
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no templates file":      {map[string]string{"SERVICE_ACTIVATION_NMS_URL": "https://nms.example"}, "SERVICE_ACTIVATION_NMS_TEMPLATES_FILE"},
		"unreadable templates":   {with("SERVICE_ACTIVATION_NMS_TEMPLATES_FILE", "/does/not/exist.json"), "failed to read the NMS templates"},
		"invalid templates":      {with("SERVICE_ACTIVATION_NMS_TEMPLATES_FILE", templatesFile(t, "[")), "invalid NMS templates"},
		"bad apply timeout":      {with("SERVICE_ACTIVATION_NMS_APPLY_TIMEOUT", "soon"), "SERVICE_ACTIVATION_NMS_APPLY_TIMEOUT"},
		"bad test timeout":       {with("SERVICE_ACTIVATION_NMS_TEST_TIMEOUT", "0s"), "SERVICE_ACTIVATION_NMS_TEST_TIMEOUT"},
		"bad rollback timeout":   {with("SERVICE_ACTIVATION_NMS_ROLLBACK_TIMEOUT", "-1s"), "SERVICE_ACTIVATION_NMS_ROLLBACK_TIMEOUT"},
		"timeouts exceed budget": {with("SERVICE_ACTIVATION_NMS_APPLY_TIMEOUT", "25s"), "more than the 30s"},
		"bad attempts":           {with("SERVICE_ACTIVATION_NMS_ATTEMPTS", "0"), "SERVICE_ACTIVATION_NMS_ATTEMPTS"},
		"bad url":                {with("SERVICE_ACTIVATION_NMS_URL", "nms.example"), "http or https"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := newNetwork(env(tc.env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestNewNetwork_RefusesTheMockInProduction(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, appEnv := range []string{"production", "prod", " Production "} {
		_, _, err := newNetwork(env(map[string]string{"APP_ENV": appEnv}))
		require.Error(t, err, appEnv)
		assert.Contains(t, err.Error(), "SERVICE_ACTIVATION_ALLOW_MOCK_NMS")
	}
	// Explicitly allowed: the mock runs (with a warning).
	for _, v := range []string{"true", "TRUE", " 1 "} {
		n, _, err := newNetwork(env(map[string]string{"APP_ENV": "production", "SERVICE_ACTIVATION_ALLOW_MOCK_NMS": v}))
		require.NoError(t, err, v)
		assert.Contains(t, typeName(n), "Mock")
	}
	for _, v := range []string{"false", "0"} {
		_, _, err := newNetwork(env(map[string]string{"APP_ENV": "prod", "SERVICE_ACTIVATION_ALLOW_MOCK_NMS": v}))
		require.Error(t, err, v)
	}
	_, _, err := newNetwork(env(map[string]string{"APP_ENV": "production", "SERVICE_ACTIVATION_ALLOW_MOCK_NMS": "maybe"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be true or false")
	// The failure hooks are refused in production even with the mock allowed.
	for _, hook := range []string{"SERVICE_ACTIVATION_MOCK_FAIL_APPLY", "SERVICE_ACTIVATION_MOCK_FAIL_TEST", "SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK"} {
		_, _, err := newNetwork(env(map[string]string{"APP_ENV": "production", "SERVICE_ACTIVATION_ALLOW_MOCK_NMS": "true", hook: "x"}))
		require.Error(t, err, hook)
		assert.Contains(t, err.Error(), hook)
	}
	// Outside production, and with a real NMS in production, nothing changes.
	for _, appEnv := range []string{"", "staging", "development"} {
		_, _, err := newNetwork(env(map[string]string{"APP_ENV": appEnv, "SERVICE_ACTIVATION_MOCK_FAIL_APPLY": "x"}))
		require.NoError(t, err, appEnv)
	}
	n, _, err := newNetwork(env(map[string]string{"APP_ENV": "production", "SERVICE_ACTIVATION_NMS_URL": "https://nms.example", "SERVICE_ACTIVATION_NMS_TEMPLATES_FILE": templatesFile(t, gponTemplate)}))
	require.NoError(t, err)
	assert.Contains(t, typeName(n), "HTTP")
}

func typeName(v any) string { return fmt.Sprintf("%T", v) }

func TestRun_InvalidRetryAndResumeSettings(t *testing.T) {
	for _, name := range []string{"SERVICE_ACTIVATION_RETRY_BUDGET", "SERVICE_ACTIVATION_RESUME_INTERVAL", "SERVICE_ACTIVATION_RESUME_AFTER"} {
		err := run(context.Background(), envWith(map[string]string{name: "soon"}))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), name)
	}
}

func TestRun_InvalidNMSConfigurationStopsStartup(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "activation_badnms"), "SERVICE_ACTIVATION_NMS_URL": "https://nms.example"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SERVICE_ACTIVATION_NMS_TEMPLATES_FILE")
}

// startWithNMS runs the service against the NMS at nmsURL and returns a function that sends an
// activation command for the external id and waits for the result event.
func startWithNMS(t *testing.T, nmsURL string, extra map[string]string) func(externalID string) (key string, body map[string]any) {
	t.Helper()
	env := map[string]string{
		"DB_URL": newDatabase(t, "activation_nms"), "HTTP_PORT": testProbePort,
		"SERVICE_ACTIVATION_NMS_URL": nmsURL, "SERVICE_ACTIVATION_NMS_TEMPLATES_FILE": templatesFile(t, gponTemplate),
		"SERVICE_ACTIVATION_NMS_TOKEN": "s3cret",
	}
	for k, v := range extra {
		env[k] = v
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(env)) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ch.Close() })
	require.Eventually(t, func() bool {
		return ch.ExchangeDeclarePassive("ex.domain.service", "topic", true, false, false, false, nil) == nil
	}, 30*time.Second, 100*time.Millisecond)
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.service.activation.#", "ex.domain.service", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	return func(externalID string) (string, map[string]any) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"externalId": externalID, "serviceOrderId": "so-" + externalID, "itemId": "1.1",
			"serviceSpecification":  map[string]any{"id": "RFS_GPON"},
			"serviceCharacteristic": []map[string]any{{"name": "vlan", "value": "100"}},
		})
		require.NoError(t, err)
		// The consumer binds its queue asynchronously: the idempotent command is repeated until answered.
		var key string
		var res map[string]any
		require.Eventually(t, func() bool {
			require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.service", "cmd.service.activation.create", false, false,
				amqp.Publishing{ContentType: "application/json", Body: body}))
			select {
			case d := <-events:
				var b struct {
					ServiceActivation map[string]any `json:"serviceActivation"`
				}
				require.NoError(t, json.Unmarshal(d.Body, &b))
				key, res = d.RoutingKey, b.ServiceActivation
				return true
			case <-time.After(500 * time.Millisecond):
				return false
			}
		}, 60*time.Second, 10*time.Millisecond, "the command was not answered")
		return key, res
	}
}

func TestRun_ActivatesThroughTheHTTPNMS(t *testing.T) {
	var auth, profile string
	nmsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		switch r.Method {
		case http.MethodPut:
			var b struct{ Profile string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			profile = b.Profile
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ref":"cfg-1"}`))
		default:
			_, _ = w.Write([]byte(`{"passed":true,"detail":"in sync"}`))
		}
	}))
	defer nmsServer.Close()
	activate := startWithNMS(t, nmsServer.URL, nil)

	key, res := activate("ok-" + uuid.NewString())

	assert.Equal(t, "evt.service.activation.completed", key)
	assert.Equal(t, "cfg-1", res["configurationRef"])
	assert.Equal(t, "Bearer s3cret", auth)
	assert.Equal(t, "gpon-residential", profile, "the specification's template is applied")
}

// The network never answers: the consumer retries a few times and dead-letters the command, and the
// resumer keeps trying until the retry budget is used up, then the activation fails and is announced.
func TestRun_AnUnreachableNMSFailsTheActivationAfterTheRetryBudget(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	activate := startWithNMS(t, closed.URL, map[string]string{
		"SERVICE_ACTIVATION_NMS_ATTEMPTS": "1", "SERVICE_ACTIVATION_RETRY_BUDGET": "6s",
		"SERVICE_ACTIVATION_RESUME_INTERVAL": "200ms", "SERVICE_ACTIVATION_RESUME_AFTER": "300ms",
	})

	key, res := activate("down-" + uuid.NewString())

	assert.Equal(t, "evt.service.activation.failed", key)
	assert.Contains(t, res["reason"], "network unavailable, gave up retrying")
	assert.Equal(t, "failed", res["state"])
}
