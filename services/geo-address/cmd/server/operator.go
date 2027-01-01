package main

import (
	"fmt"
	"strings"

	"tmf/pkg/httpport"
)

// readOperatorPort reads GEO_ADDRESS_OPERATOR_PORT: the port of the operator API, which erases an
// address by id (DELETE /operator/v1/geographicAddress/{id}). It binds 127.0.0.1 only, so the
// API is reachable from inside the pod (kubectl exec, kubectl port-forward) and from nowhere
// else, and it is the only authentication it has: what reaches the loopback interface is the
// operator's. Empty (the default) is off.
func readOperatorPort(getEnv func(string) string) (string, error) {
	port := strings.TrimSpace(getEnv("GEO_ADDRESS_OPERATOR_PORT"))
	if port == "" {
		return "", nil
	}
	if err := httpport.Validate(port); err != nil {
		return "", fmt.Errorf("invalid GEO_ADDRESS_OPERATOR_PORT %q: must be an integer from %d to %d", port, httpport.Min, httpport.Max)
	}
	if port == getEnv("HTTP_PORT") {
		return "", fmt.Errorf("GEO_ADDRESS_OPERATOR_PORT %q must differ from HTTP_PORT", port)
	}
	return port, nil
}
