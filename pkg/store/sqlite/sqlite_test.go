package sqlite_test

import (
	"testing"

	"github.com/RichToyo/Gian-IM/pkg/store"
	"github.com/RichToyo/Gian-IM/pkg/store/sqlite"
	"github.com/RichToyo/Gian-IM/pkg/store/storetest"
)

func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		db, err := sqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	})
}
