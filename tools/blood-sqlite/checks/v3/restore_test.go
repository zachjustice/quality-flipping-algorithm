//go:build bloodsqlite

package v3

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/deletionledger"
	"github.com/zachjustice/quality-flipping-algorithm/internal/journal"
)

func addUser(id, name string) string {
	return fmt.Sprintf(`INSERT INTO users (user_id, email, email_key, display_name, status, role, email_verified_at_ms, created_at_ms, updated_at_ms)
		VALUES ('%s', '%s@example.com', '%[2]s@example.com', '%[2]s', 'active', 'user', 2, 1, 3)`, id, name)
}

// anonymous requires that a report of restore-check names nobody.
func anonymous(t *testing.T, report string) {
	t.Helper()
	for _, text := range append(secretText, "carol", carol, "moved@") {
		if strings.Contains(report, text) {
			t.Errorf("the report names %s: %s", text, report)
		}
	}
}

// Each build deletes alice from the same journal. Nothing of hers stays except
// the anonymous history and what Stripe is still owed, and nothing else moves.
func TestDeletionRemovesOneAccountAndNothingElse(t *testing.T) {
	start := fixture(t)
	var reports, dumps [2]string
	for i, b := range builds(t) {
		s := newSite(t, start)
		before := dump(t, s.journal)
		reports[i] = s.succeeds(t, b, "accounts", "delete", "--user", alice)
		if !strings.Contains(reports[i], "4 Offers, 2 Offer Observations, 3 Recommendations, 2 Decisions") ||
			!strings.Contains(reports[i], "1 Linked devices, 1 Browser sessions, 1 Plugin sessions, 2 Account actions") {
			t.Errorf("the %s previews other records: %s", b.name, reports[i])
		}
		same(t, "after the preview", dump(t, s.journal), before)

		reports[i] += s.succeeds(t, b, deleteArgs(alice)...)
		dumps[i] = dump(t, s.journal)
		expected := rows(before)
		for table, all := range expected {
			expected[table] = slices.DeleteFunc(all, func(row string) bool {
				return strings.Contains(row, "alice") || strings.Contains(row, alice) || row == `["evt_1", "cus_1", 1]`
			})
		}
		for table, added := range map[string][]string{
			"security_events": {`["event-1", 1, null, null, "password.changed", "success", null, "{}"]`,
				`["event-3", 3, "` + bob + `", null, "operator.note", "success", null, "{}"]`,
				`["event-4", 4, null, "` + bob + `", "operator.note", "success", null, "{}"]`},
			"bootstrap_state":       {`[1, 1, null]`},
			"billing_cancellations": {`["cus_1", "sub_1", 1800000000000, 1800000123100, 0, 1800000000000]`},
		} {
			expected[table] = append(expected[table], added...)
			slices.Sort(expected[table])
		}
		for table, got := range rows(dumps[i]) {
			if !slices.Equal(got, expected[table]) {
				t.Errorf("the %s left in %s\n%s\nwant\n%s", b.name, table, strings.Join(got, "\n"), strings.Join(expected[table], "\n"))
			}
		}
		if users := rows(dumps[i])["users"]; len(users) != 1 || !strings.Contains(users[0], bob) {
			t.Errorf("the %s left the Accounts %q", b.name, users)
		}

		reports[i] += s.succeeds(t, b, deleteArgs(alice)...)
		same(t, "after a second deletion", dump(t, s.journal), dumps[i])
		// A backup holds live rows only, not what SQLite has not overwritten yet.
		path, _ := s.backup(t, b, "after")
		copied, contents := s.decrypted(t, path)
		if raw := read(t, copied); bytes.Contains(raw, []byte("alice")) || bytes.Contains(raw, []byte(alice)) || !bytes.Contains(raw, []byte("bob-password")) {
			t.Errorf("the %s's backup still holds alice's bytes, or none of bob's", b.name)
		}
		if r := contents.Receipts; len(r) != 1 || r[0] != (deletionledger.Receipt{AccountID: alice, RecordedAtMs: now}) {
			t.Errorf("receipts %+v", r)
		}

		// bob is the last administrator now.
		out, ok := s.flip(t, b, deleteArgs(bob)...)
		if ok || !strings.Contains(out, "last active administrator; nothing changed") {
			t.Errorf("the %s deleted the last administrator: %s", b.name, out)
		}
		reports[i] += out
		same(t, "after the refusal", dump(t, s.journal), dumps[i])
	}
	same(t, "the candidate's reports", reports[1], reports[0])
	same(t, "the candidate's journal", dumps[1], dumps[0])
}

// Each build backs up a journal whose last commit is only in the WAL, deletes
// alice and backs up again. Each build then restores the first backup with the
// receipts of the second. All four copies are the same.
func TestBackupsRestoreOnEitherBuild(t *testing.T) {
	start := fixture(t)
	stripe, late := customer(t)
	var reports, dumps, backups []string
	for _, writer := range builds(t) {
		s := newSite(t, start)
		s.stripe = stripe
		open := writer.start(t, "session", s.journal+journalOpen)
		open.do(t, "PRAGMA wal_autocheckpoint = 0", addUser(carol, "carol"))
		if bytes.Contains(read(t, s.journal), []byte("carol@")) {
			t.Fatal("the commit is in the main file already")
		}
		live := dump(t, s.journal)
		before, _ := s.backup(t, writer, "before")
		copied, contents := s.decrypted(t, before)
		backup := dump(t, copied)
		same(t, "the "+writer.name+"'s backup", content(backup), content(live))
		if contents.Manifest.SchemaVersion != journal.SchemaVersion || contents.Manifest.SnapshotAtMs != now || len(contents.Receipts) != 0 {
			t.Errorf("the backup says %+v", contents)
		}
		backups = append(backups, backup)
		open.quit(t)

		plain := s
		plain.stripe = "" // the deletion must not settle what it owes
		plain.succeeds(t, writer, deleteArgs(alice)...)
		after, _ := s.backup(t, writer, "after")
		// Since the first backup bob moved to another address, carol was disabled.
		edit(t, s.journal, `UPDATE users SET email = 'moved@example.com', email_key = 'moved@example.com', updated_at_ms = updated_at_ms + 5 WHERE user_id = '`+bob+`'`,
			`UPDATE users SET status = 'disabled' WHERE user_id = '`+carol+`'`)
		serving := dump(t, s.journal)

		for _, reader := range builds(t) {
			restored := s.path("out/" + reader.name + ".db")
			out := s.succeeds(t, reader, "accounts", "restore-check", "--backup", before, "--receipts-from", after,
				"--identity", "identity.txt", "--current-journal", s.journal, "--destination", restored)
			reports = append(reports, strings.ReplaceAll(out, reader.name+".db", "restored.db"))
			anonymous(t, out)
			private(t, restored)
			dumps = append(dumps, dump(t, restored))
			same(t, "the serving journal", dump(t, s.journal), serving)

			want(t, restored, "SELECT user_id, email, status, role, email_verified_at_ms FROM users ORDER BY email",
				carol+"|carol@example.com|disabled|user|<nil>", bob+"|moved@example.com|active|admin|7770007772")
			want(t, restored, "SELECT customer_id, subscription_id, keep_until_ms FROM billing_cancellations ORDER BY customer_id = 'cus_old', customer_id = '"+late+"'",
				"cus_1|sub_1|1800000123100", late+"|<nil>|1800002400000", "cus_old|<nil>|1")
			want(t, restored, `SELECT (SELECT count(*) FROM password_credentials), (SELECT count(*) FROM browser_sessions WHERE revoked_at_ms IS NULL),
				(SELECT count(*) FROM plugin_sessions WHERE revoked_at_ms IS NULL), (SELECT count(*) FROM plugin_refresh_recoveries),
				(SELECT count(*) FROM plugin_authorizations WHERE status IN ('pending', 'approved')),
				(SELECT count(*) FROM account_actions WHERE consumed_at_ms IS NULL AND superseded_by_action_id IS NULL AND expires_at_ms > 1800000000000)`, "0|0|0|0|0|0")
		}
		if left := names(t, s.path("out")); !slices.Equal(left, []string{"candidate.db", "reference.db"}) {
			t.Errorf("the restores left %q", left)
		}
	}
	same(t, "the candidate's backup", backups[1], backups[0])
	for i := 1; i < 4; i++ {
		same(t, fmt.Sprintf("report %d", i), reports[i], reports[0])
		same(t, fmt.Sprintf("copy %d", i), dumps[i], dumps[0])
	}
	if text := "Retired credentials: 2 Browser session(s), 1 Plugin session(s) with their access and refresh tokens, 1 refresh recovery result(s), 1 approved authorization code(s), 1 pending Plugin request(s), 2 Account action(s)."; !strings.Contains(reports[0], text) {
		t.Errorf("the report lacks %q: %s", text, reports[0])
	}
	// What a restore has no business with is as it was in the backup.
	restored, untouched := rows(dumps[0]), 0
	for table, all := range rows(backups[0]) {
		if slices.Contains([]string{"users", "password_credentials", "browser_sessions", "account_actions", "plugin_sessions", "plugin_access_tokens", "plugin_refresh_tokens",
			"plugin_refresh_recoveries", "plugin_authorizations", "security_events", "bootstrap_state", "billing_events", "billing_cancellations"}, table) {
			continue
		}
		all = slices.DeleteFunc(all, func(row string) bool { return strings.Contains(row, "alice") || strings.Contains(row, alice) })
		if !slices.Equal(restored[table], all) {
			t.Errorf("the restore changed %s\n%s\nwant\n%s", table, strings.Join(restored[table], "\n"), strings.Join(all, "\n"))
		}
		untouched += len(all)
	}
	if untouched < 30 || strings.Contains(dumps[0], "alice") || strings.Contains(dumps[0], alice) {
		t.Errorf("%d rows were compared, or alice is back", untouched)
	}
}

// Backups of every retained schema version restore to the same current journal.
// V3.sh has the reference make them.
func TestOldBackupsRestoreOnEitherBuild(t *testing.T) {
	root, restored := setting(t, "V3_UPGRADES"), 0
	stripe, _ := customer(t)
	for version := 13; version < journal.SchemaVersion; version++ {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			found, err := filepath.Glob(filepath.Join(root, fmt.Sprintf("v%d", version), "journal.db.v*-pre-v*"))
			must(t, err)
			if len(found) != 1 {
				t.Fatalf("backups %q, want one", found)
			}
			var reports [2]string
			var succeeded [2]bool
			s := newSite(t, nil)
			s.stripe = stripe
			backup := s.wrap(t, found[0], version, deletionledger.Receipt{AccountID: alice, RecordedAtMs: 1})
			for i, b := range builds(t) {
				out := s.path("out/" + b.name + ".db")
				reports[i], succeeded[i] = s.flip(t, b, "accounts", "restore-check", "--backup", backup, "--identity", "identity.txt", "--destination", out)
				reports[i] = strings.ReplaceAll(reports[i], b.name+".db", "restored.db")
				// Before v22 an operator has to say which Character traded, and
				// restore-check has no way to. It must not guess.
				if refused := version < 22 && strings.Contains(reports[i], "will not guess which Character"); succeeded[i] == refused {
					t.Fatalf("the %s: restored %v\n%s", b.name, succeeded[i], reports[i])
				}
			}
			same(t, "the candidate's report", reports[1], reports[0])
			if !succeeded[0] {
				if left := names(t, s.path("out")); len(left) != 0 {
					t.Errorf("the refusals left %q", left)
				}
				return
			}
			after := dump(t, s.path("out/reference.db"))
			same(t, "the candidate's copy", dump(t, s.path("out/candidate.db")), after)
			if !strings.Contains(after, fmt.Sprintf("# user_version\n[%d]\n", journal.SchemaVersion)) || len(rows(after)["users"]) == 0 {
				t.Error("the copy is not a current journal with an Account")
			}
			restored++
		})
	}
	if restored < journal.SchemaVersion-22 {
		t.Errorf("only %d versions restored", restored)
	}
}

// What a deletion leaves in freed pages depends on this setting. The candidate
// must not leave more than the reference.
func TestDeletedPagesAreTreatedAlike(t *testing.T) {
	var got [2][]string
	for i, b := range builds(t) {
		p := b.start(t, "session", newSite(t, nil).journal+journalOpen)
		got[i] = p.do(t, "PRAGMA secure_delete")
		p.quit(t)
	}
	if len(got[0]) != 1 || !slices.Equal(got[0], got[1]) {
		t.Errorf("secure_delete is %q and %q", got[0], got[1])
	}
}
