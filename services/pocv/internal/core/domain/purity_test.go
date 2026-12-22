package domain

import (
	"os/exec"
	"strings"
	"testing"
)

// forbiddenDeps are the infrastructure libraries the domain must never depend on, directly or
// transitively (docs/ARCHITECTURE.md s.2.2, docs/architecture/POSTGRES_STANDARDS.md s.2):
// persistence (gorm, pgx, database/sql drivers), messaging (amqp, the shared rabbitmq package)
// and HTTP (gin). Persistence models live in internal/adapter/repository.
var forbiddenDeps = []string{
	"gorm.io/",
	"github.com/jackc/pgx",
	"github.com/lib/pq",
	"github.com/rabbitmq/amqp091-go",
	"github.com/streadway/amqp",
	"tmf/pkg/rabbitmq",
	"github.com/gin-gonic/gin",
}

// forbiddenIn returns the packages of deps that match a forbidden prefix.
func forbiddenIn(deps []string) []string {
	var bad []string
	for _, d := range deps {
		for _, f := range forbiddenDeps {
			if strings.HasPrefix(d, f) {
				bad = append(bad, d)
				break
			}
		}
	}
	return bad
}

func listDeps(t *testing.T, pkg string) []string {
	t.Helper()
	out, err := exec.Command("go", "list", "-deps", pkg).Output()
	if err != nil {
		t.Fatalf("go list -deps %s: %v", pkg, err)
	}
	return strings.Fields(string(out))
}

// TestDomainHasNoInfrastructureDependencies fails when the domain package imports gorm, amqp or
// gin, even through another package.
func TestDomainHasNoInfrastructureDependencies(t *testing.T) {
	if bad := forbiddenIn(listDeps(t, ".")); len(bad) > 0 {
		t.Errorf("the domain package must not depend on infrastructure, found: %v", bad)
	}
}

// The guard must catch a real violation: the repository adapter depends on gorm.
func TestForbiddenDepsDetectsInfrastructure(t *testing.T) {
	bad := forbiddenIn(listDeps(t, "tmf/services/pocv/internal/adapter/repository"))
	found := false
	for _, d := range bad {
		if strings.HasPrefix(d, "gorm.io/") {
			found = true
		}
	}
	if !found {
		t.Errorf("the guard did not flag gorm in the repository adapter's dependencies: %v", bad)
	}
}
