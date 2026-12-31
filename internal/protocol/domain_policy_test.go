package protocol

import (
	"os"
	"testing"

	"github.com/shaul/mesh/internal/testdomains"
)

func TestMain(m *testing.M) {
	testdomains.Setup()
	os.Exit(m.Run())
}
