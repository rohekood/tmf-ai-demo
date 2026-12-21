# One-shot demo catalog seeder (see seed-catalog.sh and docker-compose.yml `catalog-seed`).
FROM alpine:3.20
RUN apk add --no-cache bash curl jq
COPY seed-catalog.sh /usr/local/bin/seed-catalog.sh
ENTRYPOINT ["/usr/local/bin/seed-catalog.sh"]
