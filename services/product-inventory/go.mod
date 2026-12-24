module tmf/services/product-inventory

go 1.26.2

require (
	github.com/google/uuid v1.6.0
	github.com/rabbitmq/amqp091-go v1.17.0
	gorm.io/driver/postgres v1.6.0
	gorm.io/gorm v1.31.2
	tmf/pkg v0.0.0
)

require github.com/golang-migrate/migrate/v4 v4.20.1

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.9.2 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/jinzhu/inflection v1.0.0 // indirect
	github.com/jinzhu/now v1.1.5 // indirect
	github.com/lib/pq v1.10.9 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)

replace tmf/pkg => ../../pkg
