# scripts/seed

Seeds for local development and for operators. **Migrations are schema only** (see
`docs/architecture/MIGRATIONS.md`): a new database has an empty catalog and no policy, and the data
below is loaded on purpose, by whoever operates the environment.

| Script | What it loads | How |
|--------|---------------|-----|
| `seed-reference-data.sh service-specs` | service catalog specifications `CFS_HSI`, `RFS_GPON`, `RFS_CPE` and the `CFS_HSI` -> `RFS_GPON` dependency (`service-specs.sql`) | psql on `tmf_service_catalog_db` |
| `seed-reference-data.sh policies` | the Product Configurator policies `router-requires-access`, `single-access-line`, `one-device-per-order` (`product-configurator-policies.sql`) | psql on `tmf_configurator_db` |
| `seed-catalog.sh` | product catalog categories, specifications and offerings, and their links to the service catalog specifications | catalog RPC API through the RabbitMQ management API, and the service catalog REST API |
| `seed-gazetteer.sh`, `seed-credit-history.sh` | gazetteer ranges, a customer's credit history | psql, see the script headers |

## Loading the reference data (operators)

The specifications are written with SQL because order decomposition and service ordering address them
by their fixed ids, which the REST API cannot choose (it always generates the id).

```sh
export SERVICE_CATALOG_PSQL='psql postgres://USER:PASSWORD@HOST:5432/tmf_service_catalog_db?sslmode=require'
export CONFIGURATOR_PSQL='psql postgres://USER:PASSWORD@HOST:5432/tmf_configurator_db?sslmode=require'
scripts/seed/seed-reference-data.sh all          # or: service-specs | policies
```

* Run it **after the services have started once** (they migrate their database at start; the script waits
  up to `SEED_TIMEOUT` seconds, default 120, until `schema_migrations` holds the newest migration, not
  dirty, so it never runs on a half-migrated schema. The version is a constant at the top of the script,
  and `seed-reference-data.test.sh` fails when it is not the newest migration file: raise it with every
  new migration of service-catalog or product-configurator).
* **Idempotent**: every row is `ON CONFLICT DO NOTHING`, so running it again, or on a database that
  already has the rows (databases that applied the former seed migrations do), changes nothing and never
  overwrites an edit. It does **not** restore nothing-by-schedule: a row you deleted comes back on the
  next run, so run it at install time, not from a scheduler.
* Rows are audited (the audit trigger stays on), attributed to the database login that ran the script.
* The specifications emit no event (as before): order decomposition learns them from its REST resync
  (`ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL`), or from the `PATCH` the catalog seed makes.
* Then, for a catalog with sellable offerings, run `seed-catalog.sh` (needs the specifications first, to
  link the offerings to them).
* The Product Catalog content (categories, offerings, prices) of a production system is the operator's
  own: `seed-catalog.sh` is the demo catalog of the compose stack.

`SEED_REFERENCE_DATA=false` skips the script (exit 0). Compose runs both seeds from the
`catalog-seed` service, in that order; `SEED_CATALOG=false docker compose up` skips both.

## Tests

`seed-reference-data.test.sh` runs offline with a psql shim. The SQL itself is run against a real
Postgres by the Go tests of `services/service-catalog` (`migrations_seed_test.go`) and
`services/product-configurator` (`migrations_test.go`), which also cover the upgrade of a database
that applied the former seed migrations.
