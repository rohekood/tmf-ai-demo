module tmf/services/service-catalog

go 1.26.2

require (
	github.com/google/uuid v1.6.0
	github.com/rabbitmq/amqp091-go v1.17.0 // indirect
	github.com/stretchr/testify v1.12.1
	tmf/pkg v0.0.0
)

require go.yaml.in/yaml/v3 v3.0.6 // indirect

replace tmf/pkg => ../../pkg
