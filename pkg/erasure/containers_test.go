package erasure_test

import (
	"context"
	"log"
	"os"
	"sync"
	"testing"

	tcRabbitmq "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
)

// The real-broker tests start their container on first use, so the pure tests
// need no container runtime, and share it for the whole run.
var (
	mqOnce sync.Once
	mqC    *tcRabbitmq.RabbitMQContainer
	mqURL  string
)

func TestMain(m *testing.M) {
	code := m.Run()
	ctx := context.Background()
	if mqC != nil {
		_ = mqC.Terminate(ctx)
	}
	os.Exit(code)
}

func rabbitURL(t *testing.T) string {
	t.Helper()
	mqOnce.Do(func() {
		ctx := context.Background()
		var err error
		mqC, err = tcRabbitmq.Run(ctx, "rabbitmq:3.12-management",
			tcRabbitmq.WithAdminUsername("guest"), tcRabbitmq.WithAdminPassword("guest"))
		if err != nil {
			log.Fatalf("start rabbitmq: %v", err)
		}
		if mqURL, err = mqC.AmqpURL(ctx); err != nil {
			log.Fatalf("amqp url: %v", err)
		}
	})
	return mqURL
}
