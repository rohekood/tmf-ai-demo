# Local/dev RabbitMQ with the TMF exchange/queue/binding topology baked in.
# Baked into the image (not bind-mounted) so it also works when the container
# engine runs on another host (remote Podman/Docker), where host paths of the
# client do not exist. Mirrors tmf-gitops clusters/dev/release/rabbitmq.
FROM rabbitmq:3.12-management
COPY rabbitmq.conf /etc/rabbitmq/conf.d/20-tmf-definitions.conf
COPY definitions.json /etc/rabbitmq/definitions.json
# The DLQ replay runbook (services/order-decomposition/docs/ARCHITECTURE.md) moves messages with a
# shovel (management UI "Move messages" or rabbitmqctl set_parameter shovel): enabled here so it
# needs no manual rabbitmq-plugins step. --offline writes /etc/rabbitmq/enabled_plugins, which
# keeps the management plugin the base image already enabled.
RUN rabbitmq-plugins --offline enable rabbitmq_shovel rabbitmq_shovel_management
