package publisher

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
)

// docKeys returns the keys of a documented object such as
// "{id, kind: text, note (why), ref: Ref {id, @x: Y}}": the text before the first ':', '(' or
// space of each comma separated entry, ignoring commas inside nested braces and brackets.
func docKeys(t *testing.T, doc string) []string {
	t.Helper()
	body := strings.TrimSpace(doc)
	require.True(t, strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}"), doc)
	body = body[1 : len(body)-1]
	var keys []string
	depth, start := 0, 0
	add := func(end int) {
		entry := strings.TrimSpace(body[start:end])
		if i := strings.IndexAny(entry, ": ("); i >= 0 {
			entry = entry[:i]
		}
		keys = append(keys, entry)
	}
	for i, r := range body {
		switch r {
		case '{', '(', '[':
			depth++
		case '}', ')', ']':
			depth--
		case ',':
			if depth == 0 {
				add(i)
				start = i + 1
			}
		}
	}
	add(len(body))
	sort.Strings(keys)
	return keys
}

// jsonKeys returns the sorted keys of a JSON object.
func jsonKeys(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &m))
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// The jeopardy alert's Go structs are pinned against the payload keys docs/interfaces/service-ordering.json
// documents: a field added to or renamed in the struct without the document (or the reverse) fails here.
// The publisher test pins the values, the handler's contract test the document's words; this ties the two.
func TestJeopardyAlertKeysMatchTheDocumentedPayload(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "service-ordering.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Payload map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))
	documented := iface[domain.EvtServiceOrderJeopardyAlert].Payload["serviceOrderJeopardyAlert"]
	require.NotEmpty(t, documented)

	body, err := json.Marshal(toJeopardyAlert(domain.Compensation{
		ExternalID: "so-1:i1:undo", ActivationExternalID: "so-1:i1", ServiceOrderID: "so-1", ItemID: "i1",
		State: domain.CompensationFailed, Attempts: 1, Reason: "r", UpdatedAt: time.Unix(1, 0),
	}))
	require.NoError(t, err)
	var event map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &event))
	require.Equal(t, []string{"serviceOrderJeopardyAlert"}, jsonKeys(t, body), "the payload has the one documented root key")
	alert := event["serviceOrderJeopardyAlert"]

	assert.Equal(t, docKeys(t, documented), jsonKeys(t, alert), "the alert's keys")

	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(alert, &fields))
	ref := documented[strings.Index(documented, "ServiceOrderRef {")+len("ServiceOrderRef "):]
	ref = ref[:strings.Index(ref, "}")+1]
	assert.Equal(t, docKeys(t, ref), jsonKeys(t, fields["serviceOrder"]), "the serviceOrder ref's keys")
}

func TestDocKeysParsesTheDocumentedShape(t *testing.T) {
	assert.Equal(t, []string{"a", "b", "c", "d"}, docKeys(t, "{a, b: text, c (note, more), d: Ref {x, y}}"))
}
