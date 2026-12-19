package sqlite_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/store"
	"github.com/RichToyo/Gian-IM/pkg/store/sqlite"
	"github.com/RichToyo/Gian-IM/pkg/store/storetest"
	_ "github.com/mattn/go-sqlite3"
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

func TestIdempotentUpgradeFromLegacySchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite3", path+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	legacyDDL := `
	CREATE TABLE conversations (id TEXT PRIMARY KEY, company TEXT NOT NULL, data BLOB NOT NULL);
	CREATE TABLE members (conv TEXT NOT NULL REFERENCES conversations ON DELETE CASCADE, id TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(conv,id));
	CREATE TABLE personal (conv TEXT NOT NULL, member TEXT NOT NULL, kind TEXT NOT NULL, target TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(conv,member,kind,target), FOREIGN KEY(conv,member) REFERENCES members ON DELETE CASCADE);
	`
	if _, err := raw.Exec(legacyDDL); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	// Open twice to verify idempotent ALTER TABLE and index creation.
	for range 2 {
		st, err := sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		svc := core.New(st, nil, nil)
		dm, err := svc.GetOrCreateDM(t.Context(), c.GetOrCreateDMCmd{
			OpID: "dm-upgrade", Actor: c.Actor{Kind: c.Human, ID: "u1"}, CompanyID: "co",
			PeerMemberID: "b1", PeerKind: c.Bot, PeerHostID: "dev1",
		})
		if err != nil || dm.ID == "" {
			t.Fatalf("GetOrCreateDM after upgrade failed: %+v, %v", dm, err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
