# One-shot catalog and reference-data seeder (see seed-catalog.sh, seed-reference-data.sh and
# docker-compose.yml `catalog-seed`). postgresql-client is for seed-reference-data.sh (psql).
FROM alpine:3.20
RUN apk add --no-cache bash curl jq postgresql-client
COPY seed-catalog.sh seed-reference-data.sh service-specs.sql product-configurator-policies.sql /usr/local/bin/
ENTRYPOINT ["/usr/local/bin/seed-catalog.sh"]
