package mcp

import (
	"slices"
	"testing"

	"github.com/shaul/mesh/internal/session"
)

func TestRunArgumentLimit(t *testing.T) {
	argv := slices.Repeat([]string{"x"}, session.MaxExecutionArgs)
	req, err := parseRunRequest(RunInput{Context: testContext, Argv: &argv})
	if err != nil || !slices.Equal(req.Argv, argv) {
		t.Fatal("run rejected a full argument list", err)
	}
	argv = append(argv, "extra")
	if _, _, err := parseRunCommand(nil, &argv); err == nil {
		t.Fatal("run accepted too many arguments")
	}
}
