//go:build bloodsqlite

package v3

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/journal"
)

// Each of these follows the ids from table to table and shows only what an
// export keeps, so it must return the same from a journal and its export. The
// numbers of alice and bob differ, so a wrong join shows.
var relations = map[string]string{
	"users": `SELECT u.status, u.created_at_ms, u.updated_at_ms, u.live_mode, c.membership, c.membership_observed_at_ms, c.linked_at_ms, p.user_id IS NOT NULL
		FROM users u JOIN characters c USING (user_id) LEFT JOIN primary_characters p USING (user_id, character_id) ORDER BY c.linked_at_ms`,
	"suggestions": `SELECT c.linked_at_ms, r.created_at_ms, r.score_generated_at_ms, r.source, r.git_sha, r.semantics, s.item_id, s.name, s.buy_price, s.sell_price,
		s.qty, s.net_unit, s.e_profit, s.p_buy, s.p_sell, s.p_buy_lcb, s.p_sell_lcb, s.q, s.horizon_hours
		FROM recommendations r JOIN characters c USING (user_id, character_id) JOIN suggestions s USING (user_id, character_id, recommendation_id) ORDER BY r.recommendation_id`,
	"ge_offers": `SELECT c.linked_at_ms, o.imported_at_ms, o.item_id, o.is_buy, o.price, o.qty_filled, o.qty_total, o.slot, o.state, o.completed_at_ms, o.posted_at_ms,
		o.spent, o.origin, o.departed, o.pairing, o.first_qty_filled, original.imported_at_ms, d.user_id = o.user_id, f.override, f.updated_at_ms
		FROM ge_offers o JOIN characters c USING (user_id, character_id) LEFT JOIN plugin_devices d USING (device_id)
		LEFT JOIN ge_offers original ON original.user_id = o.user_id AND original.character_id = o.character_id AND original.uuid = o.duplicate_of
		LEFT JOIN flip_overrides f ON f.user_id = o.user_id AND f.character_id = o.character_id AND f.uuid = o.uuid ORDER BY o.imported_at_ms`,
	"ge_offer_observations": `SELECT o.imported_at_ms, e.offer_seq, e.observed_at_ms, e.qty_filled, e.spent, e.kind, e.unresolved_reason, e.received_at_ms, d.user_id = e.user_id
		FROM ge_offer_observations e JOIN ge_offers o ON o.user_id = e.user_id AND o.character_id = e.character_id AND o.uuid = e.offer_uuid
		LEFT JOIN plugin_devices d USING (device_id) ORDER BY e.received_at_ms`,
	"decisions": `SELECT r.created_at_ms, o.imported_at_ms, d.decided_at_ms, d.item_id, d.action, d.buy, d.sell, d.qty, d.net_unit, p.user_id = d.user_id
		FROM decisions d JOIN recommendations r USING (user_id, character_id, recommendation_id)
		LEFT JOIN ge_offers o ON o.user_id = d.user_id AND o.character_id = d.character_id AND o.uuid = d.offer_uuid
		LEFT JOIN plugin_devices p ON p.device_id = d.device_id ORDER BY d.row_id`,
}

var (
	exported = map[string]int{"users": 2, "characters": 4, "primary_characters": 2, "plugin_devices": 2, "recommendations": 6, "suggestions": 6,
		"ge_offers": 8, "ge_offer_observations": 4, "decisions": 4, "flip_overrides": 2}
	secretText    = []string{"alice", "bob", alice, bob, "@example.com", "cus_", "cs_1", "evt_"}
	secretNumbers = regexp.MustCompile(`\b(777000777|88880000|50000|60000)\d+\b`)
)

// Both builds export the same journal, once with repeatable ids and once as
// flip does. The exports hold the same trading records under other ids, and
// nothing that names a person or a credential.
func TestExportsKeepTheRecordsAndNobodysIdentity(t *testing.T) {
	start := fixture(t)
	s := newSite(t, start)
	source := dump(t, s.journal)
	secrets := map[string]bool{}
	for _, n := range secretNumbers.FindAllString(source, -1) {
		secrets[n] = true
	}
	// Were these not found in the journal, not finding them would mean nothing.
	for _, text := range secretText {
		if !bytes.Contains(start, []byte(text)) {
			t.Fatalf("the journal does not contain %s", text)
		}
	}
	if len(secrets) < 20 {
		t.Fatalf("the journal contains only the numbers %q", slices.Sorted(maps.Keys(secrets)))
	}

	var repeatable, reports [2]string
	for i, b := range builds(t) {
		a, c := s.path("out/"+b.name+".db"), s.path("out/"+b.name+"-flip.db")
		report, err := b.probe("export", s.journal, a)
		must(t, err)
		reports[i] = s.succeeds(t, b, "journal", "export-research", "--out", c)
		reports[i] = regexp.MustCompile(b.name+`|[0-9a-f]{64}`).ReplaceAllString(reports[i], "X")
		repeatable[i] = regexp.MustCompile(`"database_sha256":"[0-9a-f]{64}"`).ReplaceAllString(report, "") + dump(t, a)

		for _, out := range []string{a, c} {
			m, err := journal.VerifyResearchExport(out)
			must(t, err)
			// The export names nobody and gets the mode that the umask allows.
			private(t, journal.ResearchManifestPath(out))
			info, err := os.Stat(out)
			must(t, err)
			reports[i] += info.Mode().String()
			d := dump(t, out)
			counts := map[string]int{}
			for table, all := range rows(d) {
				if len(all) > 0 && table != "sqlite_sequence" {
					counts[table] = len(all)
				}
			}
			if !maps.Equal(counts, exported) {
				t.Errorf("%s holds the rows %v, want %v", out, counts, exported)
			}
			for table, n := range exported {
				if m.RowCounts[table] != int64(n) {
					t.Errorf("the manifest of %s counts %d rows in %s, want %d", out, m.RowCounts[table], table, n)
				}
			}
			if !slices.Equal(m.Accounts, list(t, out, "SELECT user_id FROM users ORDER BY user_id")) {
				t.Errorf("the manifest of %s names %q", out, m.Accounts)
			}
			for _, file := range []string{out, journal.ResearchManifestPath(out)} {
				raw := read(t, file)
				for _, text := range secretText {
					if bytes.Contains(bytes.ToLower(raw), []byte(text)) {
						t.Errorf("%s contains %s", file, text)
					}
				}
			}
			for _, n := range secretNumbers.FindAllString(d, -1) {
				if secrets[n] {
					t.Errorf("%s contains the number %s", out, n)
				}
			}
			if !strings.Contains(d, "# integrity_check\n[\"ok\"]\n") || !strings.Contains(d, "# foreign_key_check\n\n") {
				t.Errorf("%s is not sound", out)
			}

			for name, query := range relations {
				kept := list(t, s.journal, query)
				if len(kept) < 4 {
					t.Fatalf("%s: only %d rows", name, len(kept))
				}
				want(t, out, query, kept...)
			}
			want(t, out, "SELECT email = user_id || '@research.invalid', email_key = email, display_name, role, email_verified_at_ms = created_at_ms FROM users ORDER BY created_at_ms",
				"1|1|Research Account|user|1", "1|1|Research Account|user|1")
			want(t, out, "SELECT config_json FROM recommendations WHERE created_at_ms < 2000 ORDER BY recommendation_id",
				"{}", `{"n_slots":1,"holdings":{"560":15,"nested":[1,{"deep":null}]},"blacklist_ids":[1,2.5],"members":1}`, `{"access_decision":"free"}`)
			// The newest Suggestion by id names an item, whosever it was.
			want(t, out, "SELECT DISTINCT item_id, item_name FROM ge_offers ORDER BY item_id", "560|Late rune 2", "561|item 561")
			want(t, out, "SELECT first_state, count(*) FROM ge_offers GROUP BY first_state ORDER BY first_state", "<nil>|4", "BUYING|2", "UNKNOWN|2")
			want(t, out, "SELECT state, count(*) FROM ge_offer_observations GROUP BY state ORDER BY state", "BOUGHT|2", "UNKNOWN|2")
		}
		if left := names(t, filepath.Dir(s.journal)); !slices.Equal(left, []string{"journal.db"}) {
			t.Errorf("beside the journal: %q", left)
		}
	}
	same(t, "the candidate's export", repeatable[1], repeatable[0])
	same(t, "the candidate's report", reports[1], reports[0])
	same(t, "the journal", dump(t, s.journal), source)
	// Nothing but the exports, their manifests and their locks.
	if left := names(t, s.path("out")); len(left) != 12 {
		t.Errorf("the exports left %q", left)
	}
}
