package app

import "tmf/pkg/rabbitmq"

// SetConstructors swaps the RabbitMQ constructors for the duration of a test
// and returns a restore func.
func SetConstructors(
	rpc func(string, ...rabbitmq.RPCClientOption) (*rabbitmq.RPCClient, error),
	consumer func(string, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error),
) (restore func()) {
	oldRPC, oldConsumer := newRPCClient, newConsumer
	if rpc != nil {
		newRPCClient = rpc
	}
	if consumer != nil {
		newConsumer = consumer
	}
	return func() { newRPCClient, newConsumer = oldRPC, oldConsumer }
}
