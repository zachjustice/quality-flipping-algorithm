//go:build release

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/auth"
	"github.com/zachjustice/quality-flipping-algorithm/internal/journal"
	"github.com/zachjustice/quality-flipping-algorithm/internal/store"
	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// The suite "release" runs in a directory of databases. fixture writes all of
// them, and perf.Files says which ones a workload uses.
var (
	small = market{hours: 1, items: 1786}
	week  = market{hours: 168, items: 1786}         // 3.6 million rows, as the scheduler reads
	grown = market{hours: week.hours, items: 17860} // the same with ten times the items
)

// journal.db: four Accounts with one Character each.
const (
	accountCount  = 4
	recsPerOwner  = 250
	itemsPerRec   = 8
	offersPerUser = 1500
	offerItems    = 200
	password      = "a password of the benchmark"
	journalStart  = int64(1_780_000_000_000) // ms
	mixedReaders  = 4
)

// owner is what the fixture tells the later processes in owners.json. Account
// data is only read through internal/journal.
type owner struct {
	journal.PortfolioOwner
	Email string
	Recs  []int64 // recommendation ids, oldest first
}

func suggested(rec, n int) journal.Suggestion {
	price := int64(100 + rec*itemsPerRec + n)
	return journal.Suggestion{ItemID: int64(n + 1), Name: fmt.Sprintf("Item %d", n+1), BuyPrice: price, SellPrice: price + 20, Qty: 10,
		NetUnit: 17.5, EProfit: 175, PBuy: 0.5, PSell: 0.75, Q: 0.3, HorizonHours: 4}
}

// offer n buys or sells one of offerItems items.
func offer(n int) journal.OfferRecord {
	at := journalStart + int64(n)*60_000
	posted, spent := at-30_000, int64(100+n)*10
	o := journal.OfferRecord{UUID: fmt.Sprintf("offer-%06d", n), ItemID: int64(n%offerItems + 1), ItemName: fmt.Sprintf("Item %d", n%offerItems+1),
		IsBuy: n%(2*offerItems) < offerItems, Price: int64(100 + n), QtyFilled: 10, QtyTotal: 10, State: "SOLD",
		PostedAtMs: &posted, CompletedAtMs: &at, Spent: &spent}
	if o.IsBuy {
		o.State = "BOUGHT"
	}
	return o
}

// lastBuy is the price of the newest offer to buy item.
func lastBuy(item int) float64 {
	n := item - 1
	for n+2*offerItems < offersPerUser {
		n += 2 * offerItems
	}
	return float64(100 + n)
}

func generateJournal(ctx context.Context, dir string) error {
	j, err := journal.Open(filepath.Join(dir, "journal.db"))
	if err != nil {
		return err
	}
	defer j.Close()
	hashes := make([]auth.EncodedHash, accountCount)
	for i := range hashes {
		if hashes[i], err = auth.HashPassword([]byte(password)); err != nil {
			return err
		}
	}
	accounts, err := j.Accounts().ProvisionTestAccounts(ctx, accountCount, hashes, journalStart)
	if err != nil {
		return err
	}
	owners := make([]owner, len(accounts))
	for i, account := range accounts {
		u, err := j.ForUser(account.UserID)
		if err != nil {
			return err
		}
		hash, err := journal.ParseAccountHash(fmt.Sprint(1000 + i))
		if err != nil {
			return err
		}
		found, err := u.Characters().Detect(ctx, journal.CharacterDetection{AccountHash: hash, DisplayName: fmt.Sprintf("Perf %d", i),
			Membership: "member", NowMs: journalStart})
		if err != nil {
			return err
		}
		pf, err := u.CharacterPortfolio(ctx, found.Character.CharacterID)
		if err != nil {
			return err
		}
		o := owner{journal.PortfolioOwner{UserID: account.UserID, CharacterID: found.Character.CharacterID}, account.Email, nil}
		for rec := range recsPerOwner {
			rows := make([]journal.Suggestion, itemsPerRec)
			for n := range rows {
				rows[n] = suggested(rec, n)
			}
			scored := journalStart + int64(rec)
			id, err := pf.RecordRecommendation(journal.RecommendationRecord{CreatedAtMs: scored, ScoreGeneratedAtMs: &scored,
				Source: journal.SourceRecommendation, GitSHA: "perf", Semantics: journal.SemanticsServedRecommendation,
				Config: map[string]any{"horizon_hours": 4.0}}, rows)
			if err != nil {
				return err
			}
			o.Recs = append(o.Recs, id)
		}
		owners[i] = o
		offers := make([]journal.OfferRecord, offersPerUser)
		for n := range offers {
			offers[n] = offer(n)
		}
		if _, err := pf.Offers().MergeImported(ctx, offers, journalStart+offersPerUser*60_000); err != nil {
			return err
		}
	}
	text, err := json.Marshal(owners)
	if err != nil {
		return err
	}
	return errors.Join(os.WriteFile(filepath.Join(dir, "owners.json"), text, 0o600), j.Close())
}

// fill writes a whole market with one statement. The rows are those of tickAt,
// which every expected result is computed from.
func (m market) fill(path string) error {
	s, err := store.Open(path)
	if err != nil {
		return err
	}
	if err := s.Close(); err != nil {
		return err
	}
	db, err := open(path, "&mode=rw")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, text := range []string{
		"PRAGMA synchronous=OFF", "PRAGMA cache_size=-65536",
		// store.Open creates them again.
		"DROP TRIGGER five_minute_insert_unrolls",
	} {
		if _, err := db.Exec(text); err != nil {
			return err
		}
	}
	// A transaction a day keeps the WAL short.
	for first := 0; first < m.buckets(); first += 288 {
		if _, err := db.Exec(`WITH RECURSIVE
			bucket(b) AS (VALUES (?1) UNION ALL SELECT b + 1 FROM bucket WHERE b + 1 < ?2),
			item(i) AS (VALUES (1) UNION ALL SELECT i + 1 FROM item WHERE i < ?3),
			cell(b, i, n) AS (SELECT b, i, b * 7919 + i * 104729 FROM bucket CROSS JOIN item)
			INSERT INTO five_minute SELECT ?4 + b * 300, i,
				CASE WHEN n % 11 <> 0 THEN n % 2000000 + 100 END, CASE WHEN n % 13 <> 0 THEN n % 1900000 + 50 END, n % 5000, n % 3001
			FROM cell`, first, min(first+288, m.buckets()), m.items, marketStart); err != nil {
			return err
		}
	}
	if err := expect(db, "PRAGMA wal_checkpoint(TRUNCATE)", 0, 0, 0); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	if s, err = store.Open(path); err != nil {
		return err
	}
	return s.Close()
}

func fixture(dir, flip string) error {
	if err := errors.Join(small.fill(filepath.Join(dir, "small.db")), week.fill(filepath.Join(dir, "market.db")),
		grown.fill(filepath.Join(dir, "grown.db")), generateJournal(context.Background(), dir)); err != nil {
		return err
	}
	return signIn(dir, flip)
}

func ownersOf(dir string) (out []owner, err error) {
	text, err := os.ReadFile(filepath.Join(dir, "owners.json"))
	if err == nil {
		err = json.Unmarshal(text, &out)
	}
	if err == nil && len(out) != accountCount {
		err = fmt.Errorf("%d Accounts, want %d", len(out), accountCount)
	}
	return out, err
}

// decision i answers a suggestion of owner i%accountCount.
func decision(owners []owner, i int) (owner, journal.Decision) {
	o, n := owners[i%accountCount], i/accountCount
	rec, item := n/itemsPerRec%recsPerOwner, n%itemsPerRec
	s, id := suggested(rec, item), fmt.Sprintf("decision-%d", i)
	return o, journal.Decision{DecidedAtMs: journalStart + int64(i), RecommendationID: o.Recs[rec], ItemID: s.ItemID,
		Action: []string{"accept", "skip"}[i%2], Buy: s.BuyPrice, Sell: s.SellPrice, Qty: s.Qty, NetUnit: s.NetUnit, DecisionID: &id}
}

// decisionsStored checks that the journal holds exactly the first n decisions.
// flip web stores its own time, which is not compared then.
func decisionsStored(dir string, n int, ownTime bool) error {
	j, owners, portfolios, err := onJournal(dir)
	if err != nil {
		return err
	}
	defer j.Close()
	left := n
	for k, pf := range portfolios {
		stored, err := pf.AllDecisions()
		if err != nil {
			return err
		}
		left -= len(stored)
		for i, d := range stored {
			_, want := decision(owners, i*accountCount+k)
			d.RowID, d.State = want.RowID, want.State // given by the journal
			if ownTime {
				d.DecidedAtMs = want.DecidedAtMs
			}
			if !reflect.DeepEqual(d, want) {
				return fmt.Errorf("decision %d of owner %d is not stored as sent", i, k)
			}
		}
	}
	if left != 0 {
		return fmt.Errorf("stored %d decisions, want %d", n-left, n)
	}
	return nil
}

// opened is a workload that is ready to run.
type opened struct {
	request func(i int) (float64, error)
	want    func(i int) float64
	close   func() error
}

type releaseWorkload struct {
	requests, warmup, rows int
	traced                 int    // requests of the traced run
	db                     string // the database whose settings are recorded
	open                   func(dir string) (opened, error)
	stored                 func(dir string, requests int) error
}

func onMarket(file string, m market, request func(*store.Store) func(int) (float64, error), want func(int) float64) func(string) (opened, error) {
	return func(dir string) (opened, error) {
		s, err := store.Open(filepath.Join(dir, file))
		if err != nil {
			return opened{}, err
		}
		return opened{request(s), want, s.Close}, nil
	}
}

func marketStored(check func(*sql.DB, int) error) func(string, int) error {
	return func(dir string, requests int) error {
		db, err := open(filepath.Join(dir, "market.db"), "&mode=rw")
		if err != nil {
			return err
		}
		defer db.Close()
		return errors.Join(expect(db, "PRAGMA integrity_check", "ok"), check(db, requests))
	}
}

func intactJournal(ownTime bool, count func(requests int) int) func(string, int) error {
	return func(dir string, requests int) error {
		db, err := open(filepath.Join(dir, "journal.db"), "&mode=rw")
		if err != nil {
			return err
		}
		defer db.Close()
		var violations int
		if err := db.QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&violations); err != nil {
			return err
		}
		if violations != 0 {
			return fmt.Errorf("%d foreign key violations", violations)
		}
		return errors.Join(expect(db, "PRAGMA integrity_check", "ok"), decisionsStored(dir, count(requests), ownTime))
	}
}

func none(int) int  { return 0 }
func all(n int) int { return n }

// quote reads the hours that an on-demand Quote or the Prefilter judges one item
// by: a week of five-minute rows of that item among all others.
func (m market) quote(s *store.Store) func(int) (float64, error) {
	end := marketStart + int64(m.hours)*3600 - 1
	return func(i int) (float64, error) {
		item := int64(pick(i, week.items) + 1)
		metrics, err := s.HourlyMetrics(marketStart, end, []int64{item}, quantile)
		if err != nil {
			return 0, err
		}
		sum := 0.0
		for _, h := range metrics[item] {
			sum += summary(item, h.AskVolume, h.BidVolume, h.AskVWAP, h.BidVWAP)
		}
		return sum + float64(len(metrics)), nil
	}
}

func (m market) quoteWant(i int) (sum float64) {
	for h := range m.hours {
		sum += hourOf(h, pick(i, week.items)+1)
	}
	return sum + 1
}

func portfolio(j *journal.Journal, o owner) (*journal.Portfolio, error) {
	return j.PortfolioFor(context.Background(), o.PortfolioOwner)
}

// onJournal opens the journal and the Portfolio of each owner.
func onJournal(dir string) (*journal.Journal, []owner, []*journal.Portfolio, error) {
	owners, err := ownersOf(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	j, err := journal.Open(filepath.Join(dir, "journal.db"))
	if err != nil {
		return nil, nil, nil, err
	}
	portfolios := make([]*journal.Portfolio, len(owners))
	for i, o := range owners {
		if portfolios[i], err = portfolio(j, o); err != nil {
			j.Close()
			return nil, nil, nil, err
		}
	}
	return j, owners, portfolios, nil
}

func lastBuyOf(pf *journal.Portfolio, i int) (float64, error) {
	price, err := pf.Offers().LastBuyPrice(int64(pick(i, offerItems) + 1))
	if err != nil || price == nil {
		return 0, errors.Join(err, errors.New("no price"))
	}
	return float64(*price), nil
}

func openLookup(dir string) (opened, error) {
	j, _, portfolios, err := onJournal(dir)
	if err != nil {
		return opened{}, err
	}
	return opened{func(i int) (float64, error) { return lastBuyOf(portfolios[i%accountCount], i) },
		func(i int) float64 { return lastBuy(pick(i, offerItems) + 1) }, j.Close}, nil
}

func recorder(owners []owner, portfolios []*journal.Portfolio) func(int) (float64, error) {
	return func(i int) (float64, error) {
		_, d := decision(owners, i)
		recorded, err := portfolios[i%accountCount].RecordDecision(context.Background(), d)
		if err != nil || !recorded {
			return 0, errors.Join(err, errors.New("not recorded"))
		}
		return 1, nil
	}
}

func openDecision(dir string) (opened, error) {
	j, owners, portfolios, err := onJournal(dir)
	if err != nil {
		return opened{}, err
	}
	return opened{recorder(owners, portfolios), func(int) float64 { return 1 }, j.Close}, nil
}

// openOpen opens both databases with empty caches, reads a little and closes
// them. The last connection to leave checkpoints and removes the WAL.
func openOpen(dir string) (opened, error) {
	owners, err := ownersOf(dir)
	if err != nil {
		return opened{}, err
	}
	return opened{request: func(i int) (_ float64, err error) {
		j, err := journal.Open(filepath.Join(dir, "journal.db"))
		if err != nil {
			return 0, err
		}
		defer func() { err = errors.Join(err, j.Close()) }()
		pf, err := portfolio(j, owners[i%accountCount])
		if err != nil {
			return 0, err
		}
		price, err := lastBuyOf(pf, i)
		if err != nil {
			return 0, err
		}
		s, err := store.Open(filepath.Join(dir, "small.db"))
		if err != nil {
			return 0, err
		}
		defer func() { err = errors.Join(err, s.Close()) }()
		sum, err := small.quote(s)(i)
		return price + sum, err
	}, want: func(i int) float64 { return lastBuy(pick(i, offerItems)+1) + small.quoteWant(i) }, close: func() error { return nil }}, nil
}

var releaseWorkloads = map[string]releaseWorkload{
	"open": {requests: 1000, warmup: 50, traced: 50, rows: 1 + 12*small.hours, db: "journal.db", open: openOpen,
		stored: intactJournal(false, none)},
	"lookup": {requests: 60000, warmup: 2000, traced: 2000, rows: 1, db: "journal.db", open: openLookup,
		stored: intactJournal(false, none)},
	"decision": {requests: 30000, warmup: 1000, traced: 1000, rows: 1, db: "journal.db", open: openDecision,
		stored: intactJournal(false, all)},
	"window": {requests: 1000, warmup: 2 * windowSlots, traced: windowSlots, rows: windowItems, db: "market.db",
		open:   onMarket("market.db", week, window, func(int) float64 { return windowItems }),
		stored: marketStored(windowStored)},
	"rollup": {requests: 1000, warmup: week.hours, traced: week.hours, rows: 14*week.items + 3, db: "market.db",
		open: onMarket("market.db", week, week.rollup, week.rollupWant()), stored: marketStored(week.rollupStored)},
	"quote": {requests: 2000, warmup: 100, traced: 100, rows: 12 * week.hours, db: "market.db",
		open: onMarket("market.db", week, week.quote, week.quoteWant)},
	"quote-grown": {requests: 2000, warmup: 100, traced: 100, rows: 12 * week.hours, db: "grown.db",
		open: onMarket("grown.db", grown, grown.quote, grown.quoteWant)},
	"scan": {requests: 1000, warmup: 100, traced: 100, rows: streamBuckets * week.items, db: "market.db",
		open: onMarket("market.db", week, week.stream, week.streamWant)},
}

// describe records what the engine is and the settings of a connection with the
// parameters that internal/journal or internal/store uses for path.
func describe(name, path string) (perf.Sample, error) {
	s := perf.Sample{Workload: name, PID: os.Getpid(), Settings: map[string]string{}}
	s.Engine, s.Revision = identify()
	params := "?_busy_timeout=5000"
	if filepath.Base(path) == "journal.db" {
		params = "?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000"
	}
	c, err := newConnector(path + params)
	if err != nil {
		return s, err
	}
	db := sql.OpenDB(c)
	defer db.Close()
	return s, settings(db, &s)
}

func walBytes(dir string) (total int64, err error) {
	files, err := filepath.Glob(filepath.Join(dir, "*-wal"))
	if err != nil {
		return 0, err
	}
	links, err := filepath.Glob(filepath.Join(dir, "data", "*-wal"))
	for _, f := range append(files, links...) {
		info, err := os.Stat(f)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return 0, err
		}
		total += info.Size()
	}
	return total, err
}

// digest covers the results of the timed requests in order.
func digest(results []float64) string {
	h := sha256.New()
	for _, r := range results {
		fmt.Fprintf(h, "%x\n", math.Float64bits(r))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func runRelease(name, dir, flip string) ([]perf.Sample, error) {
	switch name {
	case "mixed":
		return runMixed(dir)
	case "cli":
		s, err := runCLI(dir, flip)
		return []perf.Sample{s}, err
	case "web":
		s, err := runWeb(dir, flip)
		return []perf.Sample{s}, err
	}
	w, ok := releaseWorkloads[name]
	if !ok {
		return nil, fmt.Errorf("no workload %q", name)
	}
	s, err := describe(name, filepath.Join(dir, w.db))
	if err != nil {
		return nil, err
	}
	s.Rows, s.LatencyNS = w.requests*w.rows, make([]int64, w.requests)
	o, err := w.open(dir)
	if err != nil {
		return nil, err
	}
	defer o.close()
	results := make([]float64, w.warmup+w.requests)
	for i := range w.warmup {
		if results[i], err = o.request(i); err != nil {
			return nil, fmt.Errorf("warmup %d: %w", i, err)
		}
	}
	begin := time.Now()
	for n := range w.requests {
		if n == w.requests/2 {
			if s.PeakHalf, err = peak(); err != nil {
				return nil, err
			}
			if s.WALHalf, err = walBytes(dir); err != nil {
				return nil, err
			}
		}
		t := time.Now()
		results[w.warmup+n], err = o.request(w.warmup + n)
		s.LatencyNS[n] = int64(time.Since(t))
		if err != nil {
			return nil, fmt.Errorf("request %d: %w", n, err)
		}
	}
	s.ElapsedNS = int64(time.Since(begin))
	if s.PeakEnd, err = peak(); err != nil {
		return nil, err
	}
	if s.WALEnd, err = walBytes(dir); err != nil {
		return nil, err
	}
	for i, got := range results {
		if want := o.want(i); got != want {
			return nil, fmt.Errorf("request %d returned %v, want %v", i, got, want)
		}
	}
	s.Digest = digest(results)
	return []perf.Sample{s}, o.close()
}

const (
	mixedReads  = 6000
	mixedWrites = 10000
	mixedWarmup = 400 // requests of each kind, one kind after the other
)

// runMixed reads whole histories in several goroutines, each in a snapshot of
// its own, while one writer records decisions.
func runMixed(dir string) ([]perf.Sample, error) {
	s, err := describe("mixed", filepath.Join(dir, "journal.db"))
	if err != nil {
		return nil, err
	}
	j, owners, portfolios, err := onJournal(dir)
	if err != nil {
		return nil, err
	}
	defer j.Close()
	write := recorder(owners, portfolios)
	read := func(i int) (float64, error) {
		history, err := portfolios[i%accountCount].HistoryEvidence(context.Background())
		if err != nil {
			return 0, err
		}
		sum := 0.0
		for _, o := range history.Offers {
			sum += float64(o.Price)
		}
		return sum, nil
	}
	historySum := 0.0
	for n := range offersPerUser {
		historySum += float64(offer(n).Price)
	}
	for i := range mixedWarmup {
		if _, err := read(i); err != nil {
			return nil, err
		}
		if _, err := write(i); err != nil {
			return nil, err
		}
	}
	samples, stored, err := overlap(s, dir, historySum, read, write)
	if err != nil {
		return nil, err
	}
	if err := j.Close(); err != nil {
		return nil, err
	}
	return samples, os.WriteFile(filepath.Join(dir, "decisions"), fmt.Append(nil, mixedWarmup+stored), 0o600)
}

// overlap times read and write against each other and returns how many writes
// there were. Whoever has finished the timed requests goes on until the other has
// too, so none runs alone. The first failure stops them all and is returned.
func overlap(s perf.Sample, dir string, historySum float64, read, write func(int) (float64, error)) ([]perf.Sample, int, error) {
	var (
		group       sync.WaitGroup
		next        atomic.Int64
		readsLeft   atomic.Int64
		readsDone   = make(chan struct{})
		writesDone  = make(chan struct{})
		readNS      = make([]int64, mixedReads)
		writeNS     = make([]int64, mixedWrites)
		readElapsed atomic.Int64
		writes      = s
		stored      int
	)
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	reads := s
	reads.Workload, reads.Rows, reads.LatencyNS = "mixed reads", mixedReads*offersPerUser, readNS
	writes.Workload, writes.Rows, writes.LatencyNS = "mixed writes", mixedWrites, writeNS
	readsLeft.Store(mixedReads)
	finished := func(c chan struct{}) bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
	begin := time.Now()
	for range mixedReaders {
		group.Go(func() {
			for ctx.Err() == nil {
				n := int(next.Add(1)) - 1
				if n >= mixedReads && finished(writesDone) {
					return
				}
				t := time.Now()
				sum, err := read(n)
				d := int64(time.Since(t))
				if err != nil || sum != historySum {
					stop(errors.Join(err, fmt.Errorf("read %d returned %v, want %v", n, sum, historySum)))
					return
				}
				if n < mixedReads {
					readNS[n] = d
					if readsLeft.Add(-1) == 0 {
						readElapsed.Store(int64(time.Since(begin)))
						close(readsDone)
					}
				}
			}
		})
	}
	group.Go(func() {
		half := func(p *int64, get func() (int64, error)) {
			v, err := get()
			if err != nil {
				stop(err)
			}
			*p = v
		}
		wal := func() (int64, error) { return walBytes(dir) }
		for n := 0; ctx.Err() == nil && (n < mixedWrites || !finished(readsDone)); n++ {
			if n == mixedWrites/2 {
				half(&writes.PeakHalf, peak)
				half(&writes.WALHalf, wal)
			}
			t := time.Now()
			_, err := write(mixedWarmup + n)
			d := int64(time.Since(t))
			if err != nil {
				stop(fmt.Errorf("write %d: %w", n, err))
				return
			}
			stored++
			if n < mixedWrites {
				writeNS[n] = d
			}
			if n == mixedWrites-1 {
				writes.ElapsedNS = int64(time.Since(begin))
				half(&writes.PeakEnd, peak)
				half(&writes.WALEnd, wal)
				close(writesDone)
			}
		}
	})
	group.Wait()
	if ctx.Err() != nil {
		return nil, 0, context.Cause(ctx)
	}
	reads.ElapsedNS = readElapsed.Load()
	reads.PeakHalf, reads.PeakEnd = writes.PeakHalf, writes.PeakEnd
	reads.Digest = fmt.Sprint(historySum)
	writes.Digest = "all recorded"
	return []perf.Sample{reads, writes}, stored, nil
}

// verifyRelease checks what a run left behind in its copies.
func verifyRelease(name, dir string) error {
	switch name {
	case "mixed", "web":
		text, err := os.ReadFile(filepath.Join(dir, "decisions"))
		if err != nil {
			return err
		}
		var n int
		if _, err := fmt.Sscan(string(text), &n); err != nil {
			return err
		}
		return intactJournal(name == "web", all)(dir, n)
	case "cli":
		return releaseWorkloads["open"].stored(dir, 0)
	}
	w, ok := releaseWorkloads[name]
	if !ok {
		return fmt.Errorf("no workload %q", name)
	}
	if w.stored == nil { // reads through a link, whose target compare checks
		return nil
	}
	return w.stored(dir, w.warmup+w.requests)
}

// plan asks the timed driver, not the traced one, how it runs a query.
func plan(db *sql.DB, st perf.Statement) (steps []string, err error) {
	rows, err := db.Query("EXPLAIN QUERY PLAN "+st.SQL, st.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return nil, err
		}
		steps = append(steps, detail)
	}
	return steps, rows.Err()
}

// trace runs a few requests of a workload in the traced build.
func trace(name, dir string) (perf.TracedRun, error) {
	w, ok := releaseWorkloads[name]
	if !ok || perf.Trace == nil {
		return perf.TracedRun{}, fmt.Errorf("cannot trace %q with this build", name)
	}
	r := perf.TracedRun{Workload: name, Requests: w.traced}
	r.Engine, _ = identify()
	o, err := w.open(dir)
	if err != nil {
		return r, err
	}
	defer o.close()
	for i := range w.warmup {
		if _, err := o.request(i); err != nil {
			return r, err
		}
	}
	perf.Trace()
	begin := time.Now()
	for n := range w.traced {
		if got, err := o.request(w.warmup + n); err != nil || got != o.want(w.warmup+n) {
			return r, errors.Join(err, fmt.Errorf("request %d returned %v", n, got))
		}
	}
	r.ElapsedNS = int64(time.Since(begin))
	r.Calls = perf.Trace()
	if err := o.close(); err != nil {
		return r, err
	}
	r.Settings = perf.Trace().Settings
	if r.Settings == nil {
		r.Settings = r.Calls.Settings
	}
	r.Calls.Settings = nil
	db, err := open(filepath.Join(dir, w.db), "&mode=rw")
	if err != nil {
		return r, err
	}
	defer db.Close()
	for i, st := range r.Calls.Statements {
		// "open" also reads another database.
		if st.Query() && name != "open" {
			if r.Calls.Statements[i].Plan, err = plan(db, st); err != nil {
				return r, fmt.Errorf("%s: %w", st.SQL, err)
			}
		}
	}
	return r, nil
}

// scanAll streams a whole market once.
func scanAll(path string, m market) (perf.FullScan, error) {
	var r perf.FullScan
	r.Engine, _ = identify()
	s, err := store.Open(path)
	if err != nil {
		return r, err
	}
	defer s.Close()
	begin := time.Now()
	if err := s.ScanBucketVolumes(0, math.MaxInt64, func(v store.BucketVolume) error {
		r.Rows++
		r.Sum += float64(v.Volume)
		return nil
	}); err != nil {
		return r, err
	}
	r.NS = int64(time.Since(begin))
	if want := m.buckets() * m.items; r.Rows != want {
		return r, fmt.Errorf("scanned %d rows, want %d", r.Rows, want)
	}
	r.Peak, err = peak()
	return r, err
}

// restricted compares what a read of one item returns with that item in a read
// of the whole market, in every field. The latter writes the roll-up.
func restricted(path string) error {
	s, err := store.Open(path)
	if err != nil {
		return err
	}
	defer s.Close()
	first, last := marketStart+900, marketStart+int64(week.hours)*3600-901 // both ends within an hour
	whole, err := s.HourlyMetrics(first, last, nil, quantile)
	if err != nil {
		return err
	}
	if len(whole) != week.items {
		return fmt.Errorf("the market has %d items, want %d", len(whole), week.items)
	}
	for i := range 100 {
		item := int64(pick(i, week.items) + 1)
		one, err := s.HourlyMetrics(first, last, []int64{item}, quantile)
		if err != nil {
			return err
		}
		if len(one) != 1 || len(one[item]) != week.hours || !reflect.DeepEqual(one[item], whole[item]) {
			return fmt.Errorf("item %d differs between a restricted and a whole read", item)
		}
	}
	return nil
}

func init() { releaseMode = runReleaseMode }

func runReleaseMode(mode, name, dir, flip string) error {
	encode := json.NewEncoder(os.Stdout).Encode
	switch mode {
	case "fixture":
		return fixture(dir, flip)
	case "release":
		samples, err := runRelease(name, dir, flip)
		if err != nil {
			return err
		}
		for _, s := range samples {
			if err := encode(s); err != nil {
				return err
			}
		}
		return nil
	case "stored":
		return verifyRelease(name, dir)
	case "trace":
		r, err := trace(name, dir)
		if err != nil {
			return err
		}
		return encode(r)
	case "fullscan":
		m := map[string]market{"market.db": week, "grown.db": grown}[name]
		r, err := scanAll(filepath.Join(dir, name), m)
		if err != nil {
			return err
		}
		return encode(r)
	case "restricted":
		return restricted(filepath.Join(dir, "market.db"))
	}
	return fmt.Errorf("unknown mode %q", mode)
}
