//go:build release

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// The workloads of this file time the flip of a release from outside.

// flipEnv is the whole environment of a flip, so nothing set in the caller's
// shell reaches it.
func flipEnv(dir string, more ...string) []string {
	return append([]string{"HOME=" + dir, "TMPDIR=" + dir, "TZ=UTC", "PATH=/usr/bin:/bin", "FLIP_API_BASE=http://127.0.0.1:1"}, more...)
}

const (
	cliRequests = 1000
	cliWarmup   = 20
)

// runCLI starts flip data-summary again and again. Each process opens both
// databases, reads all of them and exits.
func runCLI(dir, flip string) (perf.Sample, error) {
	s, err := describe("cli", filepath.Join(dir, "journal.db"))
	if err != nil {
		return s, err
	}
	owners, err := ownersOf(dir)
	if err != nil {
		return s, err
	}
	s.Rows, s.LatencyNS = cliRequests*(small.buckets()*small.items+offersPerUser), make([]int64, cliRequests)
	children := func() (int64, error) {
		var u syscall.Rusage
		err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &u)
		return int64(u.Maxrss), err
	}
	all := sha256.New()
	var begin time.Time
	for i := range cliWarmup + cliRequests {
		n := i - cliWarmup
		if n == 0 {
			begin = time.Now()
		}
		if n == cliRequests/2 {
			if s.PeakHalf, err = children(); err != nil {
				return s, err
			}
		}
		cmd := exec.Command(flip, "data-summary", "--json", "--market-db", "small.db", "--journal-db", "journal.db",
			"--user", string(owners[i%accountCount].UserID))
		var stdout, stderr bytes.Buffer
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, flipEnv(dir), &stdout, &stderr
		t := time.Now()
		err := cmd.Run()
		d := int64(time.Since(t))
		if err != nil {
			return s, fmt.Errorf("%s: %w\n%s", flip, err, stderr.Bytes())
		}
		if n >= 0 {
			s.LatencyNS[n] = d
			all.Write(stdout.Bytes())
		}
		if i < accountCount {
			var got struct {
				Market struct {
					Collected int `json:"collected_timestamps"`
				}
				Journal struct {
					UserID string `json:"user_id"`
					Offers struct{ Total int }
				}
			}
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				return s, err
			}
			if got.Market.Collected != small.buckets() || got.Journal.UserID != string(owners[i].UserID) || got.Journal.Offers.Total != offersPerUser {
				return s, fmt.Errorf("flip data-summary reported %+v", got)
			}
		}
	}
	s.ElapsedNS = int64(time.Since(begin))
	if s.PeakEnd, err = children(); err != nil {
		return s, err
	}
	s.FlipPeak = s.PeakEnd
	s.Digest = hex.EncodeToString(all.Sum(nil)[:16])
	return s, nil
}

// server is one running flip web.
type server struct {
	cmd    *exec.Cmd
	output *bytes.Buffer
	base   string
	roots  *x509.CertPool
}

// startWeb starts flip web in dir with the memory limit of its systemd unit.
func startWeb(dir, flip string) (*server, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := listener.Addr().String()
	listener.Close()
	s := &server{base: "https://" + addr, roots: x509.NewCertPool(), output: &bytes.Buffer{}}
	if err := s.certificate(dir); err != nil {
		return nil, err
	}
	keys := filepath.Join(dir, "recovery.keys")
	if err := os.WriteFile(keys, []byte("1 "+strings.Repeat("33", 32)+"\n"), 0o600); err != nil {
		return nil, err
	}
	s.cmd = exec.Command(flip, "web")
	s.cmd.Dir = dir
	s.cmd.Env = flipEnv(dir, "GOMEMLIMIT=430MiB",
		"FLIP_WEB_ADDR="+addr, "FLIP_WEB_ORIGIN="+s.base,
		"FLIP_WEB_TLS_CERT_FILE="+filepath.Join(dir, "tls.crt"), "FLIP_WEB_TLS_KEY_FILE="+filepath.Join(dir, "tls.key"),
		"FLIP_WEB_COOKIE_HASH_KEY="+strings.Repeat("11", 32), "FLIP_WEB_CSRF_KEY="+strings.Repeat("22", 32),
		"FLIP_WEB_TRUSTED_PROXIES=none", "FLIP_WEB_REFRESH_RECOVERY_KEY_FILE="+keys)
	s.cmd.Stdout, s.cmd.Stderr = s.output, s.output
	if err := s.cmd.Start(); err != nil {
		return nil, err
	}
	client := s.client(nil)
	for range 400 {
		resp, err := client.Get(s.base + "/api/tax-config")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return s, nil
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	_, err = s.stop()
	return nil, fmt.Errorf("flip web did not answer: %w\n%s", err, s.output.Bytes())
}

func (s *server) certificate(dir string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return err
	}
	secret, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	s.roots.AppendCertsFromPEM(cert)
	return errors.Join(os.WriteFile(filepath.Join(dir, "tls.crt"), cert, 0o600),
		os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: secret}), 0o600))
}

func (s *server) client(jar http.CookieJar) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Jar: jar, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: s.roots}}}
}

// stop ends the server as systemd does and returns its peak resident memory.
func (s *server) stop() (int64, error) {
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		return 0, err
	}
	killed := time.AfterFunc(30*time.Second, func() { s.cmd.Process.Kill() })
	defer killed.Stop()
	if err := s.cmd.Wait(); err != nil {
		return 0, fmt.Errorf("flip web: %w\n%s", err, s.output.Bytes())
	}
	usage, ok := s.cmd.ProcessState.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0, errors.New("no resource usage on this system")
	}
	return int64(usage.Maxrss), nil
}

func call(client *http.Client, method, address string, header http.Header, body []byte) ([]byte, error) {
	req, err := http.NewRequest(method, address, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		req.Body, req.ContentLength = nil, 0
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s %s = %d: %s", method, address, resp.StatusCode, out)
	}
	return out, nil
}

func csrf(client *http.Client, base string) (http.Header, error) {
	out, err := call(client, http.MethodGet, base+"/api/auth/csrf", nil, nil)
	if err != nil {
		return nil, err
	}
	var token struct {
		Token string `json:"csrf_token"`
	}
	if err := json.Unmarshal(out, &token); err != nil {
		return nil, err
	}
	return http.Header{"X-Csrf-Token": {token.Token}, "Referer": {base + "/"}, "Content-Type": {"application/json"}}, nil
}

// inData runs f while dir/data/journal.db, where flip web looks for it, is the
// journal of dir.
func inData(dir string, f func() error) error {
	at, data := filepath.Join(dir, "journal.db"), filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	if err := os.Rename(at, filepath.Join(data, "journal.db")); err != nil {
		return err
	}
	if err := f(); err != nil {
		return err
	}
	if left, err := filepath.Glob(filepath.Join(data, "journal.db-*")); err != nil || len(left) > 0 {
		return errors.Join(err, fmt.Errorf("flip web left %v", left))
	}
	return os.Rename(filepath.Join(data, "journal.db"), at)
}

// signIn opens a Browser session for each owner in the fixture. Checking a
// password takes 64 MiB, which would hide what the timed server needs.
func signIn(dir, flip string) error {
	owners, err := ownersOf(dir)
	if err != nil {
		return err
	}
	sessions := make([][]*http.Cookie, len(owners))
	err = inData(dir, func() error {
		s, err := startWeb(dir, flip)
		if err != nil {
			return err
		}
		defer s.cmd.Process.Kill() // on a failure, it would outlive the client
		site, _ := url.Parse(s.base)
		for i, o := range owners {
			jar, _ := cookiejar.New(nil)
			client := s.client(jar)
			header, err := csrf(client, s.base)
			if err != nil {
				return err
			}
			body, _ := json.Marshal(map[string]string{"email": o.Email, "password": password})
			if _, err := call(client, http.MethodPost, s.base+"/api/auth/login", header, body); err != nil {
				return err
			}
			sessions[i] = jar.Cookies(site)
		}
		_, err = s.stop()
		return err
	})
	if err != nil {
		return err
	}
	text, err := json.Marshal(sessions)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "sessions.json"), text, 0o600)
}

const (
	webRequests   = 12000
	webWarmup     = 1200
	webWriteEvery = 100 // requests of one client
)

// runWeb has one client for each Account send its next request as soon as the
// last was answered: its Characters, a last buy price and its whole History in
// turn.
// Now and then it also records a Decision, within the server's limit of 60 at
// once. Those count for requests/s but not as latencies.
func runWeb(dir, flip string) (perf.Sample, error) {
	s, err := describe("web", filepath.Join(dir, "journal.db"))
	if err != nil {
		return s, err
	}
	owners, err := ownersOf(dir)
	if err != nil {
		return s, err
	}
	var sessions [][]*http.Cookie
	text, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err == nil {
		err = json.Unmarshal(text, &sessions)
	}
	if err != nil {
		return s, err
	}
	s.Rows, s.LatencyNS = webRequests, make([]int64, webRequests)
	decisions := 0
	err = inData(dir, func() error {
		web, err := startWeb(dir, flip)
		if err != nil {
			return err
		}
		defer web.cmd.Process.Kill() // as in signIn
		site, _ := url.Parse(web.base)
		visitors := make([]*visitor, len(owners))
		for i, o := range owners {
			jar, _ := cookiejar.New(nil)
			for _, c := range sessions[i] {
				c.Secure, c.Path = true, "/"
			}
			jar.SetCookies(site, sessions[i])
			v := &visitor{owners: owners, index: i, client: web.client(jar), base: web.base,
				path: web.base + "/api/characters/" + o.CharacterID}
			if v.header, err = csrf(v.client, v.base); err != nil {
				return err
			}
			visitors[i] = v
		}
		// Each visitor sends the requests first to last and notes their times.
		phase := func(first, last int, times []int64) error {
			var group sync.WaitGroup
			failures := make([]error, len(visitors))
			for i, v := range visitors {
				group.Go(func() {
					for n := first; n < last; n++ {
						t := time.Now()
						err := v.read(n)
						d := int64(time.Since(t))
						if err == nil && n%webWriteEvery == 0 {
							err = v.decide()
						}
						if err != nil {
							failures[i] = err
							return
						}
						if times != nil {
							times[(n-first)*len(visitors)+i] = d
						}
					}
				})
			}
			group.Wait()
			return errors.Join(failures...)
		}
		warm, half := webWarmup/accountCount, webRequests/2/accountCount
		if err := phase(0, warm, nil); err != nil {
			return err
		}
		begin := time.Now()
		if err := phase(warm, warm+half, s.LatencyNS[:webRequests/2]); err != nil {
			return err
		}
		s.ElapsedNS = int64(time.Since(begin))
		if s.PeakHalf, err = resident(web.cmd.Process.Pid); err != nil {
			return err
		}
		if s.WALHalf, err = walBytes(dir); err != nil {
			return err
		}
		begin = time.Now()
		if err := phase(warm+half, warm+2*half, s.LatencyNS[webRequests/2:]); err != nil {
			return err
		}
		s.ElapsedNS += int64(time.Since(begin))
		if s.PeakEnd, err = resident(web.cmd.Process.Pid); err != nil {
			return err
		}
		if s.WALEnd, err = walBytes(dir); err != nil {
			return err
		}
		all := sha256.New()
		for _, v := range visitors {
			fmt.Fprintf(all, "%x %x\n", v.characters, v.history)
			decisions += v.decisions
		}
		s.Digest = hex.EncodeToString(all.Sum(nil)[:16])
		s.FlipPeak, err = web.stop()
		return err
	})
	if err != nil {
		return s, err
	}
	return s, os.WriteFile(filepath.Join(dir, "decisions"), fmt.Append(nil, decisions), 0o600)
}

type visitor struct {
	owners              []owner
	index               int
	client              *http.Client
	base, path          string
	header              http.Header
	decisions           int
	characters, history []byte // of the first answer
}

// same requires that every answer to one question is the first.
func same(first *[]byte, got []byte) error {
	sum := sha256.Sum256(got)
	if *first == nil {
		*first = sum[:]
	}
	if !bytes.Equal(*first, sum[:]) {
		return fmt.Errorf("the answer changed to %.300s", got)
	}
	return nil
}

func (v *visitor) read(n int) error {
	switch n % 3 {
	case 0:
		out, err := call(v.client, http.MethodGet, v.base+"/api/characters", nil, nil)
		if err != nil {
			return err
		}
		if id := v.owners[v.index].CharacterID; !bytes.Contains(out, []byte(id)) {
			return fmt.Errorf("Character %s is not in %.300s", id, out)
		}
		return same(&v.characters, out)
	case 1:
		item := pick(n, offerItems) + 1
		out, err := call(v.client, http.MethodGet, fmt.Sprintf("%s/last-buy/%d", v.path, item), nil, nil)
		if err != nil {
			return err
		}
		if want := fmt.Sprintf(`"last_buy_price":%.0f}`, lastBuy(item)); !bytes.Contains(out, []byte(want)) {
			return fmt.Errorf("the last buy of %d is %s, want %s", item, out, want)
		}
		return nil
	default:
		out, err := call(v.client, http.MethodGet, v.path+"/history?range=all", nil, nil)
		if err != nil {
			return err
		}
		// The rest names the time of the request.
		_, after, found := bytes.Cut(out, []byte(`"summary":`))
		totals, _, closed := bytes.Cut(after, []byte("}"))
		if !found || !closed || !bytes.Contains(totals, []byte(`"flip_count":`)) || bytes.Contains(totals, []byte(`"flip_count":0`)) {
			return fmt.Errorf("the History is %.300s", out)
		}
		return same(&v.history, totals)
	}
}

func (v *visitor) decide() error {
	_, d := decision(v.owners, v.decisions*accountCount+v.index)
	body, err := json.Marshal(map[string]any{"decision_id": *d.DecisionID, "recommendation_id": d.RecommendationID, "item_id": d.ItemID,
		"action": d.Action, "buy": d.Buy, "sell": d.Sell, "qty": d.Qty, "net_unit": d.NetUnit})
	if err != nil {
		return err
	}
	out, err := call(v.client, http.MethodPost, v.path+"/decisions", v.header, body)
	if err != nil {
		return err
	}
	if !bytes.Contains(out, []byte(`"recorded":true`)) {
		return fmt.Errorf("the Decision was not recorded: %s", out)
	}
	v.decisions++
	return nil
}
