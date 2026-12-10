package daemon

import (
	"os"
	"testing"

	"github.com/Stinger911/iSync/internal/credstore"
)

func TestMain(m *testing.M) {
	credstore.SetTestWorkFactor(10) // scrypt at full strength takes seconds under -race
	os.Exit(m.Run())
}
