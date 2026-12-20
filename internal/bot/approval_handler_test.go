package bot

import (
	"testing"

	"github.com/maquinista-labs/maquinista/internal/config"
)

// decorateLinks degrades to the undecorated text when no DB pool is
// available (DATABASE_URL unset) — the card's best-effort contract: the
// approval card must still post even when its links can't be resolved.
func TestDecorateLinksWithoutPool(t *testing.T) {
	h := &ApprovalHandler{bot: &Bot{config: &config.Config{}}}
	want := "Approval required\n\n[MAQ-n] Task\nProject: maquinista\n\nbody"
	if got := h.decorateLinks("00000000-0000-0000-0000-000000000000", want); got != want {
		t.Fatalf("expected undecorated text without a pool, got %q", got)
	}
}
