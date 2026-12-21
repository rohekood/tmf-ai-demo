package domain_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The domain must never depend on persistence, messaging or HTTP frameworks
// (docs/ARCHITECTURE.md s.2.2, docs/architecture/POSTGRES_STANDARDS.md s.2).
func TestDomainDependsOnNoInfrastructure(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	require.NoError(t, err, string(out))

	forbidden := []string{"gorm.io/", "github.com/rabbitmq/amqp091-go", "github.com/streadway/amqp", "github.com/gin-gonic/gin", "tmf/pkg/rabbitmq", "database/sql"}
	for _, dep := range strings.Fields(string(out)) {
		for _, f := range forbidden {
			require.Falsef(t, strings.HasPrefix(dep, f), "domain package depends on %s", dep)
		}
	}
}
