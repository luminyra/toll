package budget_test

import (
	"testing"

	"github.com/luminyra/toll/budget"
	"github.com/luminyra/toll/internal/budgettest"
)

func TestMemoryStoreContract(t *testing.T) {
	budgettest.Run(t, &budget.MemoryStore{})
}

func TestMemoryStoreTrackers(t *testing.T) {
	budgettest.RunTrackers(t, &budget.MemoryStore{})
}
