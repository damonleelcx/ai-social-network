package persona

import (
	"strings"
	"testing"
	"time"

	"github.com/damonleelcx/ai-social-network/internal/edition"
)

// Suki's instructions follow the account's edition, not the server's.
func TestSystemFollowsTheEdition(t *testing.T) {
	g := System(Style{Language: "en", Edition: edition.Global}, time.Now(), "state", "")
	c := System(Style{Language: "en", Edition: edition.China}, time.Now(), "state", "")
	if strings.Contains(g, "CHINA EDITION") || !strings.Contains(c, "CHINA EDITION") {
		t.Fatal("the China edition note follows the edition")
	}
}
