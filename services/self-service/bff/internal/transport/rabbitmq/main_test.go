package rabbitmq

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	rabbitContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
)

// brokerURL is the AMQP URL of the RabbitMQ container shared by the tests in
// this package.
var brokerURL string

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

// run starts the broker, runs the tests and always terminates the container,
// even when the tests fail (os.Exit would skip deferred cleanup in TestMain).
func run(m *testing.M) int {
	ctx := context.Background()

	rabbit, err := rabbitContainer.Run(ctx,
		"rabbitmq:3-management",
		testcontainers.WithWaitStrategy(
			wait.ForLog("Server startup complete").
				WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		log.Printf("failed to start rabbitmq: %v", err)
		return 1
	}
	defer func() {
		if err := rabbit.Terminate(ctx); err != nil {
			log.Printf("failed to terminate rabbitmq: %v", err)
		}
	}()

	brokerURL, err = rabbit.AmqpURL(ctx)
	if err != nil {
		log.Printf("failed to get rabbitmq URL: %v", err)
		return 1
	}
	if err = awaitBroker(brokerURL, brokerReadyTimeout); err != nil {
		log.Printf("rabbitmq container started but the broker is not ready: %v", err)
		return 1
	}

	return m.Run()
}
