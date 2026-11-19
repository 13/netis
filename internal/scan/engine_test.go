package scan

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"netis/internal/events"
	"netis/internal/store"
)

type fakeSweeper struct {
	results []Result
	err     error
	calls   int
}

func (f *fakeSweeper) Sweep(ctx context.Context, cidr string) ([]Result, error) {
	f.calls++
	return f.results, f.err
}

func testEngine(t *testing.T) (*Engine, *store.Store, *fakeSweeper, int64) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b := events.NewBroker()
	fs := &fakeSweeper{}
	e := &Engine{
		Store:   st,
		Events:  events.NewService(st, b),
		Broker:  b,
		Sweeper: fs,
		ARP: func() (map[string]string, error) {
			return map[string]string{"10.0.0.9": "bc:24:11:00:00:01"}, nil
		},
		Resolve: func(ctx context.Context, ip string) string { return "" },
	}
	snID, _ := st.CreateSubnet(t.Context(), store.Subnet{CIDR: "10.0.0.0/24", Kind: "lan", ScanEnabled: true, ScanIntervalSec: 120})
	return e, st, fs, snID
}

type countKicker struct {
	n      int
	probes []int64
}

func (k *countKicker) Kick()                 { k.n++ }
func (k *countKicker) Probe(sn store.Subnet) { k.probes = append(k.probes, sn.ID) }

func TestSweepKicksAutofill(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	k := &countKicker{}
	e.Autofill = k
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1}}
	sn, _ := st.GetSubnet(t.Context(), snID)
	if err := e.RunSubnet(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	if k.n != 1 {
		t.Fatalf("kicks = %d", k.n)
	}
	if len(k.probes) != 1 || k.probes[0] != snID {
		t.Fatalf("probes = %v, want [%d]", k.probes, snID)
	}
}

func TestShouldRunScan(t *testing.T) {
	cases := []struct {
		name    string
		kind    string
		enabled bool
		manual  bool
		want    bool
	}{
		{"auto enabled lan", "lan", true, false, true},
		{"auto disabled lan", "lan", false, false, false},
		{"manual disabled lan", "lan", false, true, true},
		{"manual wireguard", "wireguard", true, true, false},
		{"auto wireguard", "wireguard", true, false, false},
	}
	for _, c := range cases {
		sn := store.Subnet{Kind: c.kind, ScanEnabled: c.enabled}
		if got := shouldRunScan(sn, c.manual); got != c.want {
			t.Errorf("%s: shouldRunScan=%v want %v", c.name, got, c.want)
		}
	}
}

func TestAutoCreatesUnknownDevice(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.2}}
	sn, _ := st.GetSubnet(t.Context(), snID)
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListDevices(t.Context())
	if len(rows) != 1 {
		t.Fatalf("devices=%+v", rows)
	}
	d := rows[0]
	if d.Name != "unknown-bc:24:11:00:00:01" || d.Source != "scan" || !d.Online {
		t.Fatalf("device=%+v", d)
	}
	evs, _ := st.ListEvents(t.Context(), 5)
	if len(evs) != 1 || evs[0].Type != "device_new" {
		t.Fatalf("events=%+v", evs)
	}
	// Details are written in sentence case.
	if want := "New device unknown-bc:24:11:00:00:01 at 10.0.0.9"; evs[0].Details != want {
		t.Errorf("details = %q, want %q", evs[0].Details, want)
	}
}

func TestOfflineAfterThreeMisses(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	e.RunSubnet(context.Background(), sn) // creates + online
	fs.results = nil                      // device disappears
	for i := 0; i < 3; i++ {
		e.RunSubnet(context.Background(), sn)
	}
	rows, _ := st.ListDevices(t.Context())
	if rows[0].Online {
		t.Fatal("should be offline after 3 misses")
	}
	evs, _ := st.ListEvents(t.Context(), 10)
	var hasOffline bool
	for _, ev := range evs {
		if ev.Type == "offline" {
			hasOffline = true
		}
	}
	if !hasOffline {
		t.Fatalf("no offline event: %+v", evs)
	}
}

func TestIPChangeDetectedByMAC(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	e.RunSubnet(context.Background(), sn)
	// same MAC shows up on a new IP
	e.ARP = func() (map[string]string, error) {
		return map[string]string{"10.0.0.42": "bc:24:11:00:00:01"}, nil
	}
	fs.results = []Result{{IP: "10.0.0.42", Alive: true, RTTms: 1.0}}
	e.RunSubnet(context.Background(), sn)
	rows, _ := st.ListDevices(t.Context())
	if len(rows) != 1 {
		t.Fatalf("must not duplicate device: %+v", rows)
	}
	found := false
	for _, ip := range rows[0].IPs {
		if ip.IP == "10.0.0.42" {
			found = true
		}
	}
	if !found {
		t.Fatalf("new IP missing: %+v", rows[0].IPs)
	}
}

// TestAvailabilityStableAcrossIPChange guards against the closing loop in
// RunSubnet mis-marking a MAC-matched iface missed on the same sweep it
// changed IP: the iface's old IP is no longer alive, but the iface itself
// was seen (on its new IP), so it must not be recorded as down. It also
// verifies the stale old IP is retired from the subnet's occupancy.
func TestAvailabilityStableAcrossIPChange(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}

	iface, ok, err := st.FindIfaceByMAC(t.Context(), "bc:24:11:00:00:01")
	if err != nil || !ok {
		t.Fatalf("iface not found: ok=%v err=%v", ok, err)
	}
	ifID := iface.ID

	// same MAC shows up at a new IP in the very next sweep
	e.ARP = func() (map[string]string, error) {
		return map[string]string{"10.0.0.42": "bc:24:11:00:00:01"}, nil
	}
	fs.results = []Result{{IP: "10.0.0.42", Alive: true, RTTms: 1.0}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}

	pct, err := st.AvailabilityPct(t.Context(), ifID, "1970-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if pct != 100.0 {
		t.Fatalf("availability degraded across IP change: got %v, want 100", pct)
	}

	known, err := st.ListSubnetIfaceIPs(t.Context(), snID)
	if err != nil {
		t.Fatal(err)
	}
	var haveOld, haveNew bool
	for _, k := range known {
		if k.IP == "10.0.0.9" {
			haveOld = true
		}
		if k.IP == "10.0.0.42" {
			haveNew = true
		}
	}
	if haveOld {
		t.Fatalf("stale old IP 10.0.0.9 still present in subnet occupancy: %+v", known)
	}
	if !haveNew {
		t.Fatalf("new IP 10.0.0.42 missing from subnet occupancy: %+v", known)
	}
}

// TestManualTriggerRunsDisabledSubnet verifies the manual Trigger path bypasses
// the auto-scan flag: a disabled (non-WireGuard) subnet is still scanned on
// demand.
func TestManualTriggerRunsDisabledSubnet(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	sn.ScanEnabled = false
	if err := st.UpdateSubnet(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}

	sched := NewScheduler(e, st)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		sched.Start(ctx)
		close(done)
	}()

	sched.Trigger(snID)
	<-done // wait for Start to return; establishes happens-before for fs.calls

	if fs.calls == 0 {
		t.Fatal("sweeper was not called for a manually-triggered disabled subnet")
	}
	rows, err := st.ListDevices(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("manual scan of a disabled subnet created no devices")
	}
}

func TestSchedulerRecordsScanStatus(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	sn, _ := st.GetSubnet(t.Context(), snID)
	sched := NewScheduler(e, st)
	sched.run(context.Background(), sn, false) // one sweep
	list, _ := st.ListIntegrationStatus(t.Context())
	if len(list) != 1 || list[0].Name != "scan" || !list[0].OK {
		t.Fatalf("scan status=%+v", list)
	}
	if !strings.Contains(list[0].Detail, sn.CIDR) {
		t.Fatalf("detail should mention the subnet: %q", list[0].Detail)
	}
}

// TestOfflineAfterFollowsSetting checks that a threshold saved in Settings
// takes effect on the next sweep of a running engine. It used to be read once
// at startup, so an admin who lowered it saw the new value in the form while
// the scanner kept using the old one until the process restarted.
func TestOfflineAfterFollowsSetting(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	e.RunSubnet(context.Background(), sn) // creates + online

	if err := st.SetSetting(t.Context(), "offline_after", "1"); err != nil {
		t.Fatal(err)
	}
	fs.results = nil // device disappears
	e.RunSubnet(context.Background(), sn)

	rows, _ := st.ListDevices(t.Context())
	if rows[0].Online {
		t.Fatal("one miss with offline_after=1 must mark the device offline")
	}
}

// TestOfflineAfterIgnoresUnusableSetting keeps a garbage or out-of-range
// setting from turning every sweep into an offline flap: the default stands.
func TestOfflineAfterIgnoresUnusableSetting(t *testing.T) {
	e, st, _, _ := testEngine(t)
	for _, v := range []string{"", "abc", "0", "-1", "11"} {
		if err := st.SetSetting(t.Context(), "offline_after", v); err != nil {
			t.Fatal(err)
		}
		if got := e.offlineAfter(t.Context()); got != defaultOfflineAfter {
			t.Errorf("offline_after=%q: got %d want %d", v, got, defaultOfflineAfter)
		}
	}
}

// TestKnownIPWithDifferentMACIsNewDevice covers DHCP handing a known device's
// address to a different machine. The ARP MAC no longer matches, so the IP
// must not vouch for the old device: the newcomer is discovered and the old
// device takes a miss instead of being marked online.
func TestKnownIPWithDifferentMACIsNewDevice(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	old, _, _ := st.FindIfaceByMAC(t.Context(), "bc:24:11:00:00:01")

	e.ARP = func() (map[string]string, error) {
		return map[string]string{"10.0.0.9": "aa:bb:cc:00:00:02"}, nil
	}
	if err := st.SetSetting(t.Context(), "offline_after", "1"); err != nil {
		t.Fatal(err)
	}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}

	if _, ok, _ := st.FindIfaceByMAC(t.Context(), "aa:bb:cc:00:00:02"); !ok {
		t.Fatal("the new MAC at the reused IP was not discovered")
	}
	if online, _, _ := st.IfaceOnline(t.Context(), old.ID); online {
		t.Fatal("the old device must miss the sweep, not be marked online by its former IP")
	}
}

// TestSwappedIPsFollowMACs covers two known devices trading addresses: each
// must be matched by MAC and moved, not credited to the other.
func TestSwappedIPsFollowMACs(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	e.ARP = func() (map[string]string, error) {
		return map[string]string{"10.0.0.9": "aa:00:00:00:00:01", "10.0.0.10": "aa:00:00:00:00:02"}, nil
	}
	fs.results = []Result{{IP: "10.0.0.9", Alive: true}, {IP: "10.0.0.10", Alive: true}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	e.ARP = func() (map[string]string, error) {
		return map[string]string{"10.0.0.9": "aa:00:00:00:00:02", "10.0.0.10": "aa:00:00:00:00:01"}, nil
	}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}

	rows, _ := st.ListDevices(t.Context())
	if len(rows) != 2 {
		t.Fatalf("swap must not create devices: %+v", rows)
	}
	known, _ := st.ListSubnetIfaceIPs(t.Context(), snID)
	want := map[string]string{"10.0.0.9": "aa:00:00:00:00:02", "10.0.0.10": "aa:00:00:00:00:01"}
	if len(known) != 2 {
		t.Fatalf("occupancy=%+v", known)
	}
	for _, k := range known {
		if k.MAC == nil || *k.MAC != want[k.IP] {
			t.Fatalf("%s held by %v, want %s", k.IP, k.MAC, want[k.IP])
		}
	}
	evs, _ := st.ListEvents(t.Context(), 10)
	changed := 0
	for _, ev := range evs {
		if ev.Type == "ip_changed" {
			changed++
		}
	}
	if changed != 2 {
		t.Fatalf("want 2 ip_changed events, got %d: %+v", changed, evs)
	}
}

// TestKnownIPWithoutARPStaysMatched keeps routed subnets working: with no ARP
// entry there is nothing to contradict the IP, so it still identifies the
// device.
func TestKnownIPWithoutARPStaysMatched(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	e.ARP = func() (map[string]string, error) { return map[string]string{}, nil }
	if err := st.SetSetting(t.Context(), "offline_after", "1"); err != nil {
		t.Fatal(err)
	}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListDevices(t.Context())
	if len(rows) != 1 || !rows[0].Online {
		t.Fatalf("devices=%+v", rows)
	}
}

// TestProbeErrorIsNotAMiss keeps a host whose probe could not be sent from
// being counted as down: its state is unknown, not offline.
func TestProbeErrorIsNotAMiss(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(t.Context(), "offline_after", "1"); err != nil {
		t.Fatal(err)
	}
	fs.results = []Result{{IP: "10.0.0.9", Err: errors.New("sendto: no buffer space")}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListDevices(t.Context())
	if !rows[0].Online {
		t.Fatal("a probe error must not count as a miss")
	}
}

// TestSweepErrorAppliesNoMisses checks a failed sweep is reported as a scan
// error and leaves device state alone.
func TestSweepErrorAppliesNoMisses(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	fs.results = []Result{{IP: "10.0.0.9", Alive: true, RTTms: 1.0}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(t.Context(), "offline_after", "1"); err != nil {
		t.Fatal(err)
	}
	fs.results, fs.err = nil, errors.New("254 of 254 probes failed")
	if err := e.RunSubnet(context.Background(), sn); err == nil {
		t.Fatal("want sweep error")
	}
	rows, _ := st.ListDevices(t.Context())
	if !rows[0].Online {
		t.Fatal("a failed sweep must not mark devices missed")
	}
	evs, _ := st.ListEvents(t.Context(), 1)
	if len(evs) != 1 || evs[0].Type != "scan_error" || !strings.HasPrefix(evs[0].Details, "Subnet ") {
		t.Fatalf("events=%+v", evs)
	}
}

// TestPrivateMACNewDevice covers a phone with a randomized address: the
// device is named for it and the event explains the MAC will not be stable.
func TestPrivateMACNewDevice(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	e.ARP = func() (map[string]string, error) {
		return map[string]string{"10.0.0.9": "da:a1:19:00:00:01"}, nil
	}
	fs.results = []Result{{IP: "10.0.0.9", Alive: true}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListDevices(t.Context())
	if len(rows) != 1 || rows[0].Name != "private-da:a1:19:00:00:01" {
		t.Fatalf("devices=%+v", rows)
	}
	evs, _ := st.ListEvents(t.Context(), 1)
	if len(evs) != 1 || !strings.Contains(evs[0].Details, "randomized MAC") {
		t.Fatalf("events=%+v", evs)
	}
}

// TestSweepFillsEmptyHostnameOnly covers name discovery for devices that are
// already known: a nameless iface gets the discovered name, one that has a
// hostname keeps it.
func TestSweepFillsEmptyHostnameOnly(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	e.ARP = func() (map[string]string, error) {
		return map[string]string{"10.0.0.9": "aa:00:00:00:00:09", "10.0.0.10": "aa:00:00:00:00:10"}, nil
	}
	fs.results = []Result{{IP: "10.0.0.9", Alive: true}, {IP: "10.0.0.10", Alive: true}}
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	named, _, _ := st.FindIfaceByMAC(t.Context(), "aa:00:00:00:00:10")
	if err := st.SetIfaceHostnameIfEmpty(t.Context(), named.ID, "user-set"); err != nil {
		t.Fatal(err)
	}

	e.Resolve = func(ctx context.Context, ip string) string { return "found-" + ip }
	e.nameMiss = nil // forget the first sweep's misses instead of waiting them out
	if err := e.RunSubnet(context.Background(), sn); err != nil {
		t.Fatal(err)
	}
	a, _, _ := st.FindIfaceByMAC(t.Context(), "aa:00:00:00:00:09")
	if a.Hostname == nil || *a.Hostname != "found-10.0.0.9" {
		t.Fatalf("empty hostname not filled: %v", a.Hostname)
	}
	b, _, _ := st.FindIfaceByMAC(t.Context(), "aa:00:00:00:00:10")
	if b.Hostname == nil || *b.Hostname != "user-set" {
		t.Fatalf("existing hostname overwritten: %v", b.Hostname)
	}
}

// reuseIP records a device at 10.0.0.9 with MAC a (dhcp), then sweeps again
// with ARP saying MAC b answers there. It returns the first device's iface.
func reuseIP(t *testing.T, e *Engine, st *store.Store, fs *fakeSweeper, sn store.Subnet, a, b string) store.Iface {
	t.Helper()
	e.ARP = func() (map[string]string, error) { return map[string]string{"10.0.0.9": a}, nil }
	fs.results = []Result{{IP: "10.0.0.9", Alive: true}}
	if err := e.RunSubnet(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	old, ok, _ := st.FindIfaceByMAC(t.Context(), a)
	if !ok {
		t.Fatal("first device not recorded")
	}
	e.ARP = func() (map[string]string, error) { return map[string]string{"10.0.0.9": b}, nil }
	if err := e.RunSubnet(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	return old
}

func holders(t *testing.T, st *store.Store, snID int64, ip string) []string {
	t.Helper()
	known, err := st.ListSubnetIfaceIPs(t.Context(), snID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, k := range known {
		if k.IP == ip && k.MAC != nil {
			out = append(out, *k.MAC)
		}
	}
	return out
}

// TestReusedIPNewDeviceTakesOverLease: DHCP hands a departed device's address
// to a newcomer. The newcomer holds it alone; no conflict is left behind.
func TestReusedIPNewDeviceTakesOverLease(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	reuseIP(t, e, st, fs, sn, "aa:00:00:00:00:01", "aa:00:00:00:00:02")

	if got := holders(t, st, snID, "10.0.0.9"); len(got) != 1 || got[0] != "aa:00:00:00:00:02" {
		t.Fatalf("10.0.0.9 held by %v, want only the newcomer", got)
	}
	if c, _ := st.ConflictingIPs(t.Context(), snID); len(c) != 0 {
		t.Fatalf("reused DHCP address reported as a conflict: %v", c)
	}
}

// TestReusedIPKnownDeviceTakesOverLease: the address goes to a device netis
// already knows from elsewhere in the subnet.
func TestReusedIPKnownDeviceTakesOverLease(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	e.ARP = func() (map[string]string, error) {
		return map[string]string{"10.0.0.9": "aa:00:00:00:00:01", "10.0.0.20": "aa:00:00:00:00:02"}, nil
	}
	fs.results = []Result{{IP: "10.0.0.9", Alive: true}, {IP: "10.0.0.20", Alive: true}}
	if err := e.RunSubnet(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	// The first device leaves; the second renews onto its address.
	e.ARP = func() (map[string]string, error) { return map[string]string{"10.0.0.9": "aa:00:00:00:00:02"}, nil }
	fs.results = []Result{{IP: "10.0.0.9", Alive: true}}
	if err := e.RunSubnet(t.Context(), sn); err != nil {
		t.Fatal(err)
	}

	if got := holders(t, st, snID, "10.0.0.9"); len(got) != 1 || got[0] != "aa:00:00:00:00:02" {
		t.Fatalf("10.0.0.9 held by %v, want only the device that moved there", got)
	}
	if c, _ := st.ConflictingIPs(t.Context(), snID); len(c) != 0 {
		t.Fatalf("reused DHCP address reported as a conflict: %v", c)
	}
}

// TestReusedIPKeepsStaticClaim: a static assignment is a person's (or a
// reservation's) decision, so another MAC answering there is a real conflict.
func TestReusedIPKeepsStaticClaim(t *testing.T) {
	e, st, fs, snID := testEngine(t)
	sn, _ := st.GetSubnet(t.Context(), snID)
	e.ARP = func() (map[string]string, error) { return map[string]string{"10.0.0.9": "aa:00:00:00:00:01"}, nil }
	fs.results = []Result{{IP: "10.0.0.9", Alive: true}}
	if err := e.RunSubnet(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	old, _, _ := st.FindIfaceByMAC(t.Context(), "aa:00:00:00:00:01")
	if err := st.UpsertIPAssignment(t.Context(), old.ID, snID, "10.0.0.9", "static"); err != nil {
		t.Fatal(err)
	}
	e.ARP = func() (map[string]string, error) { return map[string]string{"10.0.0.9": "aa:00:00:00:00:02"}, nil }
	if err := e.RunSubnet(t.Context(), sn); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.ConflictingIPs(t.Context(), snID); len(c["10.0.0.9"]) != 2 {
		t.Fatalf("static claim plus another MAC must stay a conflict, got %v", c)
	}
}

// moveSubnets records MAC m at 10.0.0.9 in subnet A, then has it answer only
// at 10.0.1.9 in subnet B, sweeping B and A alternately for rounds rounds
// with offline_after=2. It returns the store, both subnet IDs and the iface.
func moveSubnets(t *testing.T, rounds int, static bool) (*store.Store, int64, int64, store.Iface) {
	t.Helper()
	e, st, fs, aID := testEngine(t)
	a, _ := st.GetSubnet(t.Context(), aID)
	bID, err := st.CreateSubnet(t.Context(), store.Subnet{CIDR: "10.0.1.0/24", Kind: "lan", ScanEnabled: true, ScanIntervalSec: 120})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := st.GetSubnet(t.Context(), bID)
	if err := st.SetSetting(t.Context(), "offline_after", "2"); err != nil {
		t.Fatal(err)
	}
	const m = "aa:00:00:00:00:01"
	e.ARP = func() (map[string]string, error) { return map[string]string{"10.0.0.9": m}, nil }
	fs.results = []Result{{IP: "10.0.0.9", Alive: true}}
	if err := e.RunSubnet(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	iface, _, _ := st.FindIfaceByMAC(t.Context(), m)
	if static {
		if err := st.UpsertIPAssignment(t.Context(), iface.ID, aID, "10.0.0.9", "static"); err != nil {
			t.Fatal(err)
		}
	}
	e.ARP = func() (map[string]string, error) { return map[string]string{"10.0.1.9": m}, nil }
	for range rounds {
		fs.results = []Result{{IP: "10.0.1.9", Alive: true}}
		if err := e.RunSubnet(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		fs.results = []Result{{IP: "10.0.0.9", Alive: false}}
		if err := e.RunSubnet(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	return st, aID, bID, iface
}

// TestMovedSubnetRetiresOldDHCPAddress: a device that turns up in another
// subnet has left the old one. Its old DHCP address is retired rather than
// missed sweep after sweep, so it neither flaps offline nor loses availability.
func TestMovedSubnetRetiresOldDHCPAddress(t *testing.T) {
	st, aID, bID, iface := moveSubnets(t, 3, false)
	if got := holders(t, st, aID, "10.0.0.9"); len(got) != 0 {
		t.Fatalf("old subnet still holds the moved device: %v", got)
	}
	if got := holders(t, st, bID, "10.0.1.9"); len(got) != 1 {
		t.Fatalf("new subnet holders = %v", got)
	}
	if online, _, _ := st.IfaceOnline(t.Context(), iface.ID); !online {
		t.Fatal("a device answering in its new subnet must stay online")
	}
	evs, _ := st.ListEvents(t.Context(), 50)
	for _, ev := range evs {
		if ev.Type == "offline" {
			t.Fatalf("moved device flapped offline: %+v", ev)
		}
	}
}

// TestMovedSubnetKeepsStaticAddress: a static address is a person's decision,
// so it stays (and is missed) even when the device answers elsewhere.
func TestMovedSubnetKeepsStaticAddress(t *testing.T) {
	st, aID, _, _ := moveSubnets(t, 1, true)
	if got := holders(t, st, aID, "10.0.0.9"); len(got) != 1 {
		t.Fatalf("static address in the old subnet was removed: %v", got)
	}
}

// silentTwoSubnets records MAC m answering at ipA in subnet a and ipB in
// subnet b, then has it go silent everywhere for rounds rounds (offline_after
// 2). The device is down, not moved: both rows must stay.
func silentTwoSubnets(t *testing.T, cidrB, ipA, ipB string) (*store.Store, int64, int64, store.Iface) {
	t.Helper()
	e, st, fs, aID := testEngine(t)
	a, _ := st.GetSubnet(t.Context(), aID)
	bID, err := st.CreateSubnet(t.Context(), store.Subnet{CIDR: cidrB, Kind: "lan", ScanEnabled: true, ScanIntervalSec: 120})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := st.GetSubnet(t.Context(), bID)
	if err := st.SetSetting(t.Context(), "offline_after", "2"); err != nil {
		t.Fatal(err)
	}
	const m = "aa:00:00:00:00:01"
	e.ARP = func() (map[string]string, error) { return map[string]string{ipA: m, ipB: m}, nil }
	fs.results = []Result{{IP: ipA, Alive: true}}
	if err := e.RunSubnet(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	fs.results = []Result{{IP: ipB, Alive: true}}
	if err := e.RunSubnet(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	iface, _, _ := st.FindIfaceByMAC(t.Context(), m)
	e.ARP = func() (map[string]string, error) { return map[string]string{}, nil }
	for range 3 {
		fs.results = []Result{{IP: ipA, Alive: false}}
		if err := e.RunSubnet(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		fs.results = []Result{{IP: ipB, Alive: false}}
		if err := e.RunSubnet(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	return st, aID, bID, iface
}

// TestSilentDeviceOnTwoVLANsKeepsBothAddresses: one MAC on two VLANs (a
// router's subinterfaces) going down is an outage, not a move.
func TestSilentDeviceOnTwoVLANsKeepsBothAddresses(t *testing.T) {
	st, aID, bID, iface := silentTwoSubnets(t, "10.0.1.0/24", "10.0.0.9", "10.0.1.9")
	if got := holders(t, st, aID, "10.0.0.9"); len(got) != 1 {
		t.Fatalf("address in subnet A lost on an outage: %v", got)
	}
	if got := holders(t, st, bID, "10.0.1.9"); len(got) != 1 {
		t.Fatalf("address in subnet B lost on an outage: %v", got)
	}
	if online, _, _ := st.IfaceOnline(t.Context(), iface.ID); online {
		t.Fatal("a device silent everywhere must go offline")
	}
}

// TestSilentDeviceInNestedSubnetsKeepsBothAddresses: the scanner records a
// host of a nested /28 in both subnets; going down must not cost it either.
func TestSilentDeviceInNestedSubnetsKeepsBothAddresses(t *testing.T) {
	st, aID, bID, iface := silentTwoSubnets(t, "10.0.0.0/28", "10.0.0.9", "10.0.0.9")
	if got := holders(t, st, aID, "10.0.0.9"); len(got) != 1 {
		t.Fatalf("address in the outer subnet lost on an outage: %v", got)
	}
	if got := holders(t, st, bID, "10.0.0.9"); len(got) != 1 {
		t.Fatalf("address in the inner subnet lost on an outage: %v", got)
	}
	if online, _, _ := st.IfaceOnline(t.Context(), iface.ID); online {
		t.Fatal("a device silent everywhere must go offline")
	}
}
