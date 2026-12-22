package rabbitmq

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go/exec"
)

// waitConsuming blocks until every queue has a consumer, i.e. the listener finished its
// topology setup and is consuming. It replaces a fixed sleep that only hoped the listener was
// ready. Each probe uses its own channel because a passive declare of a missing queue makes the
// broker close the channel.
func waitConsuming(t *testing.T, queues ...string) {
	t.Helper()
	require.Eventually(t, func() bool {
		ch, err := sharedConn.Channel()
		if err != nil {
			return false
		}
		defer func() { _ = ch.Close() }()
		for _, name := range queues {
			q, err := ch.QueueDeclarePassive(name, true, false, false, false, nil)
			if err != nil || q.Consumers == 0 {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "listener did not start consuming %v", queues)
}

// waitQueuesDrained blocks until the queues hold no ready and no unacknowledged messages, i.e.
// every delivery has been handled (acked or nacked).
func waitQueuesDrained(t *testing.T, queues ...string) {
	t.Helper()
	require.Eventually(t, func() bool {
		code, out, err := rabbitInstance.Exec(context.Background(),
			[]string{"rabbitmqctl", "list_queues", "--quiet", "--no-table-headers", "name", "messages", "messages_unacknowledged"},
			exec.Multiplexed())
		if err != nil || code != 0 {
			return false
		}
		buf := new(strings.Builder)
		b := make([]byte, 4096)
		for {
			n, rerr := out.Read(b)
			buf.Write(b[:n])
			if rerr != nil {
				break
			}
		}
		seen := 0
		for _, line := range strings.Split(buf.String(), "\n") {
			f := strings.Fields(line)
			if len(f) != 3 {
				continue
			}
			for _, name := range queues {
				if f[0] != name {
					continue
				}
				seen++
				total, e1 := strconv.Atoi(f[1])
				unacked, e2 := strconv.Atoi(f[2])
				if e1 != nil || e2 != nil || total != 0 || unacked != 0 {
					return false
				}
			}
		}
		return seen == len(queues)
	}, 30*time.Second, 50*time.Millisecond, "queues %v were not drained", queues)
}
