# Local/dev Postgres with the per-service databases created on first start.
# The init script is baked into the image (not bind-mounted) so it also works
# when the container engine runs on another host (remote Podman/Docker).
# Build context: ./scripts
FROM postgres:15
COPY db-init.sql /docker-entrypoint-initdb.d/init.sql
