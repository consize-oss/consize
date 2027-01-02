// Package pgtest gives tests the PostgreSQL they run against.
package pgtest

import (
	"os"
	"testing"
)

// Variable names the connection URL of a disposable PostgreSQL.
const Variable = "CONSIZE_TEST_DATABASE_URL"

// URL returns the connection URL. Without one the test is skipped on a
// developer's machine and fails in CI, where a skipped test would look like a
// passed one.
func URL(t testing.TB) string {
	t.Helper()
	address, missing := decide(os.Getenv)
	switch {
	case address != "":
		return address
	case missing:
		t.Fatalf("%s is not set: this test needs PostgreSQL and must not be skipped in CI", Variable)
	default:
		t.Skipf("%s is not set; run through scripts/test/with-postgres.sh", Variable)
	}
	return ""
}

func decide(getenv func(string) string) (address string, required bool) {
	address = getenv(Variable)
	return address, address == "" && getenv("CI") != ""
}
