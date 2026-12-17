package attachments

import (
	"strings"
	"testing"

	"github.com/RichToyo/Gian-IM/server/migrations"
)

func TestMessagingExtensionMigrationsAreStandalone(t *testing.T) {
	messagesExt, err := migrations.FS.ReadFile("007_messages_ext.sql")
	if err != nil {
		t.Fatal(err)
	}
	unread, err := migrations.FS.ReadFile("008_unread.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"message_attachments", "message_reactions", "also_send"} {
		if !strings.Contains(string(messagesExt), required) {
			t.Errorf("007_messages_ext.sql does not contain %q", required)
		}
	}
	if !strings.Contains(string(unread), "thread_read_cursors") {
		t.Error("008_unread.sql does not create thread_read_cursors")
	}
	combined := string(messagesExt) + string(unread)
	for _, reservedTable := range []string{"web_identities", "web_sessions", "admin_", "im_asks"} {
		if strings.Contains(combined, reservedTable) {
			t.Errorf("migrations unexpectedly depend on another track: %q", reservedTable)
		}
	}
}
