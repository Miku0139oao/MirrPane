package mdns

import (
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

// buildTXT reproduces the record bytes Start would publish, without needing a
// live multicast socket.
func testAdvertiser(pin bool) *Advertiser {
	info := protocol.NewDeviceInfo("映屏", "AA:BB:CC:DD:EE:FF")
	info.PairingID = "0000"
	info.PublicKey = "deadbeef"
	return &Advertiser{name: "映屏", port: 7000, device: info, pinPW: pin}
}

func TestTXTRecordWireFormat(t *testing.T) {
	a := testAdvertiser(false)
	// Populate the record fields the way Start does.
	a.airplay = []string{
		"deviceid=" + protocol.AirplayDeviceID(a.device.MAC),
		"features=" + protocol.FeaturesString(),
		"pw=false",
		"pk=" + a.device.PublicKey,
	}
	a.raopTXT = []string{"txtvers=1", "deviceid=" + protocol.RAOPDeviceID(a.device.MAC)}

	rec := a.TXTRecord(false)
	// Every entry must be length-prefixed: parse the blob back.
	got, ok := parseTXT(rec)
	if !ok {
		t.Fatalf("record is not well-formed: %q", rec)
	}
	if got["deviceid"] != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("deviceid = %q, want the lowercase _airplay form", got["deviceid"])
	}
	if got["pw"] != "false" {
		t.Fatalf("pw = %q", got["pw"])
	}

	raop, _ := parseTXT(a.TXTRecord(true))
	if raop["deviceid"] != "AABBCCDDEEFF" {
		t.Fatalf("raop deviceid = %q, want the uppercase separator-free form", raop["deviceid"])
	}
}

func TestDeviceIDForms(t *testing.T) {
	if got := protocol.AirplayDeviceID("AA:BB:CC:DD:EE:FF"); got != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("airplay form = %q", got)
	}
	if got := protocol.RAOPDeviceID("aa:bb:cc:dd:ee:ff"); got != "AABBCCDDEEFF" {
		t.Fatalf("raop form = %q", got)
	}
}

type fakeService struct {
	instance string
	service  string
	iface    net.Interface
	txt      []string
	stops    int
	onStop   func()
}

func (s *fakeService) Shutdown() {
	s.onStop()
}

type fakeLAN struct {
	mu           sync.Mutex
	current      lanInterface
	err          error
	resolveCalls int
	lastSelector string
	failService  string
	services     []*fakeService
	events       []string
}

type fakeLANState struct {
	resolveCalls int
	lastSelector string
	services     []fakeService
	events       []string
}

// These helpers release the fake's lock before the test calls the advertiser:
// advertiser callbacks take a.mu before f.mu, never the other way around.
func (f *fakeLAN) setInterface(index int, ipv4 string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current.iface.Index = index
	f.current.ipv4 = ipv4
}

func (f *fakeLAN) setAddresses(index int, ipv4, ipv6 string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current.iface.Index = index
	f.current.ipv4 = ipv4
	f.current.ipv6 = ipv6
}

func (f *fakeLAN) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeLAN) setRegistrationFailure(service string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failService = service
}

func (f *fakeLAN) snapshot() fakeLANState {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := fakeLANState{
		resolveCalls: f.resolveCalls,
		lastSelector: f.lastSelector,
		services:     make([]fakeService, len(f.services)),
		events:       slices.Clone(f.events),
	}
	for i, s := range f.services {
		state.services[i] = *s
		state.services[i].txt = slices.Clone(s.txt)
	}
	return state
}

// wireWatchdogFake points a's dependencies at f, recording the selector each
// resolution receives.
func wireWatchdogFake(a *Advertiser, f *fakeLAN) {
	a.watchInterval = 10 * time.Millisecond
	a.watchInterface = func() (<-chan struct{}, func()) { return nil, func() {} }
	a.resolveInterface = func(selector string) (lanInterface, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.resolveCalls++
		f.lastSelector = selector
		return f.current, f.err
	}
	a.register = func(instance, service, domain string, port int, txt []string, ifaces []net.Interface) (serviceServer, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if service == f.failService {
			return nil, errors.New("multicast registration unavailable")
		}
		if len(ifaces) != 1 {
			return nil, errors.New("expected exactly one LAN interface")
		}
		s := &fakeService{
			instance: instance,
			service:  service,
			iface:    ifaces[0],
			txt:      slices.Clone(txt),
		}
		s.onStop = func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			s.stops++
			f.events = append(f.events, "stop "+service)
		}
		f.services = append(f.services, s)
		f.events = append(f.events, "start "+service)
		return s, nil
	}
}

func newWatchdogTestAdvertiser() (*Advertiser, *fakeLAN) {
	return newWatchdogTestAdvertiserWithSelector("")
}

func newWatchdogTestAdvertiserWithSelector(selector string) (*Advertiser, *fakeLAN) {
	f := &fakeLAN{current: lanInterface{
		iface: net.Interface{Index: 7, Name: "Wi-Fi"},
		ipv4:  "192.168.1.20",
	}}
	var a *Advertiser
	if selector == "" {
		a = testAdvertiser(false)
	} else {
		info := protocol.NewDeviceInfo("映屏", "AA:BB:CC:DD:EE:FF")
		info.PairingID = "0000"
		info.PublicKey = "deadbeef"
		a = NewWithInterface("映屏", 7000, info, selector)
	}
	wireWatchdogFake(a, f)
	return a, f
}

func watchdogTick(a *Advertiser) {
	synctest.Wait()
	time.Sleep(a.watchInterval)
	synctest.Wait()
}

func TestWatchdogRefreshesOnInterfaceChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f := newWatchdogTestAdvertiser()
		changed := make(chan struct{}, 1)
		released := false
		a.watchInterface = func() (<-chan struct{}, func()) {
			return changed, func() { released = true }
		}
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		defer a.Stop()
		synctest.Wait()
		f.setInterface(8, "192.168.1.20")
		changed <- struct{}{}
		synctest.Wait()
		state := f.snapshot()
		if state.resolveCalls != 2 || len(state.services) != 4 {
			t.Fatalf("change notification: %d lookups, %d services", state.resolveCalls, len(state.services))
		}
		a.Stop()
		if !released {
			t.Fatal("interface change registration was not released on Stop")
		}
	})
}

func TestWatchdogSameInterfaceDoesNotRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f := newWatchdogTestAdvertiser()
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		defer a.Stop()
		done := a.done
		if err := a.Start(); err != nil || a.done != done {
			t.Fatalf("repeated Start replaced the watchdog: %v", err)
		}
		for range 3 {
			watchdogTick(a)
		}
		state := f.snapshot()
		if state.resolveCalls != 4 || len(state.services) != 2 {
			t.Fatalf("unchanged LAN: %d lookups, %d services", state.resolveCalls, len(state.services))
		}
		for _, s := range state.services {
			if s.stops != 0 {
				t.Fatalf("unchanged LAN stopped %s", s.service)
			}
		}
		a.Stop()
		a.Stop()
		select {
		case <-done:
		default:
			t.Fatal("Stop returned before the watchdog exited")
		}
		watchdogTick(a)
		state = f.snapshot()
		if state.resolveCalls != 4 {
			t.Fatal("watchdog kept resolving after Stop")
		}
		for _, s := range state.services {
			if s.stops != 1 {
				t.Fatalf("repeated Stop shut down %s %d times", s.service, s.stops)
			}
		}
	})
}

func TestWatchdogChangedInterfaceRestartsBothServices(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index int
		ipv4  string
	}{
		{"index", 8, "192.168.1.20"},
		{"IPv4", 7, "192.168.1.21"},
		{"index and IPv4", 8, "192.168.2.20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, f := newWatchdogTestAdvertiser()
				if err := a.Start(); err != nil {
					t.Fatal(err)
				}
				defer a.Stop()
				synctest.Wait()
				f.setInterface(tc.index, tc.ipv4)
				watchdogTick(a)
				state := f.snapshot()
				if len(state.services) != 4 {
					t.Fatalf("got %d service registrations, want 4", len(state.services))
				}
				wantEvents := []string{
					"start _airplay._tcp", "start _raop._tcp",
					"stop _raop._tcp", "stop _airplay._tcp",
					"start _airplay._tcp", "start _raop._tcp",
				}
				if !slices.Equal(state.events, wantEvents) {
					t.Fatalf("restart order = %v, want %v", state.events, wantEvents)
				}
				for i, old := range state.services[:2] {
					next := state.services[i+2]
					if old.stops != 1 || next.stops != 0 || next.iface.Index != tc.index {
						t.Fatalf("%s: old stops %d, new stops %d, interface %d", old.service, old.stops, next.stops, next.iface.Index)
					}
					if old.instance != next.instance || !slices.Equal(old.txt, next.txt) {
						t.Fatalf("restart changed %s identity or TXT records", old.service)
					}
				}
				watchdogTick(a)
				if len(f.snapshot().services) != 4 {
					t.Fatal("stable replacement LAN restarted again")
				}
			})
		})
	}
}

// A first refresh that fails — no usable LAN interface at startup — must not
// fail Start: the watchdog is armed and advertises once an interface appears.
func TestStartRetriesAfterInitialLANFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f := newWatchdogTestAdvertiser()
		f.setError(errors.New("mdns: no multicast-capable LAN interface with a usable IPv4 address"))
		if err := a.Start(); err != nil {
			t.Fatalf("Start failed without a LAN interface: %v", err)
		}
		defer a.Stop()
		if a.String() != "not advertising" {
			t.Fatalf("advertising without a LAN interface: %s", a.String())
		}
		if calls := f.snapshot().resolveCalls; calls != 1 {
			t.Fatalf("initial lookups = %d, want 1", calls)
		}
		synctest.Wait()
		f.setError(nil)
		watchdogTick(a)
		state := f.snapshot()
		if len(state.services) != 2 || a.String() == "not advertising" {
			t.Fatalf("LAN appearing after a failed Start: %d services, %q", len(state.services), a.String())
		}
		for _, s := range state.services {
			if s.stops != 0 {
				t.Fatalf("new service %s was stopped", s.service)
			}
		}
	})
}

func TestWatchdogRecoversAfterLANLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f := newWatchdogTestAdvertiser()
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		defer a.Stop()
		synctest.Wait()
		f.setError(errors.New("LAN disconnected"))
		watchdogTick(a)
		if a.String() != "not advertising" {
			t.Fatal("still advertising after losing the LAN")
		}
		for _, s := range f.snapshot().services {
			if s.stops != 1 {
				t.Fatalf("LAN loss left %s running", s.service)
			}
		}
		f.setError(nil)
		watchdogTick(a)
		if len(f.snapshot().services) != 4 || a.String() == "not advertising" {
			t.Fatal("advertising did not recover when the same LAN returned")
		}
	})
}

func TestWatchdogRetriesRegistration(t *testing.T) {
	for _, service := range []string{"_airplay._tcp", "_raop._tcp"} {
		t.Run(service, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, f := newWatchdogTestAdvertiser()
				if err := a.Start(); err != nil {
					t.Fatal(err)
				}
				defer a.Stop()
				done := a.done
				synctest.Wait()
				f.setInterface(7, "192.168.1.21")
				f.setRegistrationFailure(service)
				watchdogTick(a)
				wantServices := 2
				if service == "_raop._tcp" {
					wantServices++ // AirPlay remains available while RAOP retries.
				}
				state := f.snapshot()
				if len(state.services) != wantServices {
					t.Fatalf("registration failure: %d services, want %d", len(state.services), wantServices)
				}
				if err := a.Start(); err != nil || a.done != done {
					t.Fatalf("Start replaced a retrying watchdog: %v", err)
				}
				f.setRegistrationFailure("")
				watchdogTick(a)
				state = f.snapshot()
				if len(state.services) != 4 {
					t.Fatalf("retry created %d services, want 4", len(state.services))
				}
				for _, s := range state.services[2:] {
					if s.stops != 0 {
						t.Fatalf("retry stopped the new %s", s.service)
					}
				}
			})
		})
	}
}

func TestStopDuringWatchdogRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f := newWatchdogTestAdvertiser()
		entered, release := make(chan struct{}), make(chan struct{})
		register := a.register
		a.register = func(instance, service, domain string, port int, txt []string, ifaces []net.Interface) (serviceServer, error) {
			if ifaces[0].Index == 8 && service == "_airplay._tcp" {
				close(entered)
				<-release
			}
			return register(instance, service, domain, port, txt, ifaces)
		}
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		defer a.Stop()
		done := a.done
		synctest.Wait()
		f.setInterface(8, "192.168.1.20")
		time.Sleep(a.watchInterval)
		<-entered
		stopping, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			close(stopping)
			a.Stop()
			close(stopped)
		}()
		<-stopping
		close(release)
		<-stopped
		select {
		case <-done:
		default:
			t.Fatal("Stop returned with a live watchdog")
		}
		state := f.snapshot()
		if len(state.services) != 4 {
			t.Fatalf("expected an in-flight restart, got %d registrations", len(state.services))
		}
		for _, s := range state.services {
			if s.stops != 1 {
				t.Fatalf("Stop left %s with %d shutdowns", s.service, s.stops)
			}
		}
		calls := state.resolveCalls
		watchdogTick(a)
		if f.snapshot().resolveCalls != calls || a.String() != "not advertising" {
			t.Fatal("watchdog restarted after Stop returned")
		}
	})
}

func TestConcurrentStartStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f := newWatchdogTestAdvertiser()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if err := a.Start(); err != nil {
					t.Errorf("Start: %v", err)
				}
				a.Stop()
			})
		}
		wg.Wait()
		a.Stop()
		for _, s := range f.snapshot().services {
			if s.stops != 1 {
				t.Fatalf("concurrent Stop shut down %s %d times", s.service, s.stops)
			}
		}
		// A stopped advertiser can be started again with a fresh watchdog.
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		defer a.Stop()
		watchdogTick(a)
		state := f.snapshot()
		for _, s := range state.services[len(state.services)-2:] {
			if s.stops != 0 {
				t.Fatalf("an old watchdog stopped the new %s", s.service)
			}
		}
	})
}

// Status reports the advertised interface and addresses, refresh attempts and
// the retry state as the watchdog fails and recovers.
func TestStatusReportsAdvertisingAndRetryState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f := newWatchdogTestAdvertiser()
		f.setAddresses(7, "192.168.1.20", "2001:db8::20")

		before := a.Status()
		if before.Advertising || before.Watching || before.Retrying || before.AirPlay || before.RAOP {
			t.Fatalf("before Start status = %+v, want idle", before)
		}
		if before.Interface != "" || before.InterfaceIndex != 0 || len(before.IPv4) != 0 || len(before.IPv6) != 0 || before.Attempts != 0 || !before.LastAttempt.IsZero() || !before.LastSuccess.IsZero() {
			t.Fatalf("before Start status = %+v, want empty interface and history", before)
		}
		if before.IPv4 == nil || before.IPv6 == nil {
			t.Fatalf("before Start address lists are nil, want empty slices: %+v", before)
		}

		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		defer a.Stop()
		st := a.Status()
		if !st.Advertising || !st.Watching || !st.AirPlay || !st.RAOP || st.Retrying {
			t.Fatalf("advertising status = %+v, want advertising + watching + both services", st)
		}
		if st.Interface != "Wi-Fi" || st.InterfaceIndex != 7 {
			t.Fatalf("interface = %q (index %d), want Wi-Fi (index 7)", st.Interface, st.InterfaceIndex)
		}
		if !slices.Equal(st.IPv4, []string{"192.168.1.20"}) || !slices.Equal(st.IPv6, []string{"2001:db8::20"}) {
			t.Fatalf("addresses = IPv4 %v IPv6 %v", st.IPv4, st.IPv6)
		}
		if st.LastError != "" || st.RAOPError != "" || st.ConsecutiveFailures != 0 || st.Attempts != 1 {
			t.Fatalf("initial refresh state = %+v", st)
		}
		if st.LastAttempt.IsZero() || st.LastSuccess.IsZero() || !st.LastSuccess.Equal(st.LastAttempt) {
			t.Fatalf("first attempt timestamps: attempt=%v success=%v", st.LastAttempt, st.LastSuccess)
		}
		firstSuccess := st.LastSuccess

		// An adapter change replaces the interface and addresses.
		synctest.Wait()
		f.setAddresses(8, "192.168.2.5", "")
		watchdogTick(a)
		st = a.Status()
		if !st.Advertising || st.Interface != "Wi-Fi" || st.InterfaceIndex != 8 ||
			!slices.Equal(st.IPv4, []string{"192.168.2.5"}) || len(st.IPv6) != 0 {
			t.Fatalf("after interface change status = %+v", st)
		}
		if st.Attempts != 2 || st.ConsecutiveFailures != 0 || st.Retrying {
			t.Fatalf("after interface change attempts = %d, failures = %d, retrying = %v", st.Attempts, st.ConsecutiveFailures, st.Retrying)
		}
		secondSuccess := st.LastSuccess
		if !secondSuccess.After(firstSuccess) {
			t.Fatalf("interface change LastSuccess = %v, want later than %v", secondSuccess, firstSuccess)
		}

		// Losing the interface stops advertising but keeps the watchdog armed.
		f.setError(errors.New("LAN disconnected"))
		watchdogTick(a)
		st = a.Status()
		if st.Advertising || st.AirPlay || st.RAOP || !st.Watching || !st.Retrying {
			t.Fatalf("after LAN loss status = %+v, want watching + retrying and not advertising", st)
		}
		if st.Interface != "" || st.InterfaceIndex != 0 || len(st.IPv4) != 0 || len(st.IPv6) != 0 {
			t.Fatalf("after LAN loss interface = %q [%d] %v %v, want empty", st.Interface, st.InterfaceIndex, st.IPv4, st.IPv6)
		}
		if !strings.Contains(st.LastError, "LAN disconnected") {
			t.Fatalf("after LAN loss LastError = %q", st.LastError)
		}
		if st.ConsecutiveFailures != 1 || st.Attempts != 3 || !st.LastSuccess.Equal(secondSuccess) {
			t.Fatalf("after LAN loss failures=%d attempts=%d lastSuccess=%v, want 1/3 and the previous success", st.ConsecutiveFailures, st.Attempts, st.LastSuccess)
		}

		watchdogTick(a)
		st = a.Status()
		if st.ConsecutiveFailures != 2 || st.Attempts != 4 || !st.Retrying {
			t.Fatalf("second failure: failures=%d attempts=%d retrying=%v", st.ConsecutiveFailures, st.Attempts, st.Retrying)
		}

		// The same interface returning clears the error and resumes advertising.
		f.setError(nil)
		f.setAddresses(7, "192.168.1.20", "2001:db8::20")
		watchdogTick(a)
		st = a.Status()
		if !st.Advertising || !st.AirPlay || !st.RAOP || st.Retrying || st.ConsecutiveFailures != 0 || st.Attempts != 5 {
			t.Fatalf("after recovery status = %+v", st)
		}
		if st.LastError != "" || st.Interface != "Wi-Fi" || st.InterfaceIndex != 7 {
			t.Fatalf("after recovery error=%q interface=%q [%d]", st.LastError, st.Interface, st.InterfaceIndex)
		}
		if !st.LastSuccess.After(firstSuccess) {
			t.Fatalf("recovery LastSuccess = %v, want later than %v", st.LastSuccess, firstSuccess)
		}

		// Stop disarms the watchdog and clears the advertised interface.
		a.Stop()
		st = a.Status()
		if st.Advertising || st.Watching || st.Retrying || st.AirPlay || st.RAOP {
			t.Fatalf("after Stop status = %+v, want stopped", st)
		}
		if st.Interface != "" || st.InterfaceIndex != 0 || len(st.IPv4) != 0 || len(st.IPv6) != 0 {
			t.Fatalf("after Stop interface = %q [%d] %v %v, want empty", st.Interface, st.InterfaceIndex, st.IPv4, st.IPv6)
		}
	})
}

// A registration failure keeps the resolved interface in Status (so the UI can
// say which adapter was tried) and marks the watchdog as retrying. A failed
// optional RAOP registration is reported separately without stopping AirPlay.
func TestStatusReportsRegistrationFailures(t *testing.T) {
	t.Run("airplay", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, f := newWatchdogTestAdvertiser()
			f.setRegistrationFailure("_airplay._tcp")
			if err := a.Start(); err != nil {
				t.Fatal(err)
			}
			defer a.Stop()
			st := a.Status()
			if st.Advertising || st.AirPlay || st.RAOP || !st.Watching || !st.Retrying {
				t.Fatalf("failed _airplay registration status = %+v", st)
			}
			if st.Interface != "Wi-Fi" || st.InterfaceIndex != 7 || !slices.Equal(st.IPv4, []string{"192.168.1.20"}) {
				t.Fatalf("failed registration lost the attempted interface: %+v", st)
			}
			if !strings.Contains(st.LastError, "register _airplay._tcp") || st.ConsecutiveFailures != 1 || st.Attempts != 1 {
				t.Fatalf("failed registration error state = %+v", st)
			}
			if !st.LastSuccess.IsZero() {
				t.Fatalf("failed registration recorded a success at %v", st.LastSuccess)
			}

			f.setRegistrationFailure("")
			watchdogTick(a)
			st = a.Status()
			if !st.Advertising || !st.AirPlay || !st.RAOP || st.Retrying || st.LastError != "" || st.ConsecutiveFailures != 0 || st.Attempts != 2 {
				t.Fatalf("recovered registration status = %+v", st)
			}
		})
	})

	t.Run("raop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, f := newWatchdogTestAdvertiser()
			f.setRegistrationFailure("_raop._tcp")
			if err := a.Start(); err != nil {
				t.Fatal(err)
			}
			defer a.Stop()
			st := a.Status()
			if !st.Advertising || !st.AirPlay || st.RAOP {
				t.Fatalf("RAOP failure status = %+v, want AirPlay advertising without RAOP", st)
			}
			if st.Retrying || st.LastError != "" || st.ConsecutiveFailures != 0 || st.Attempts != 1 {
				t.Fatalf("RAOP failure counted as a refresh failure: %+v", st)
			}
			if st.RAOPError == "" {
				t.Fatal("RAOPError is empty after a failed _raop._tcp registration")
			}

			f.setRegistrationFailure("")
			watchdogTick(a)
			st = a.Status()
			if !st.Advertising || !st.RAOP || st.RAOPError != "" || st.Attempts != 2 {
				t.Fatalf("RAOP recovery status = %+v", st)
			}
		})
	})
}

// The configured interface selector reaches every resolution attempt. The
// default resolver rejects an invalid selector without touching any adapter.
func TestInterfaceSelectorReachesResolver(t *testing.T) {
	t.Run("recorded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, f := newWatchdogTestAdvertiserWithSelector("12")
			if err := a.Start(); err != nil {
				t.Fatal(err)
			}
			defer a.Stop()
			watchdogTick(a)
			if got := f.snapshot().lastSelector; got != "12" {
				t.Fatalf("resolver selector = %q, want 12", got)
			}
			if err := a.Start(); err != nil {
				t.Fatal(err)
			}
			// A repeated Start while the watchdog is armed keeps the history.
			if st := a.Status(); st.Attempts != 2 {
				t.Fatalf("repeated Start reset attempts to %d, want 2", st.Attempts)
			}
		})
	})

	t.Run("invalid selector stays offline and reports why", func(t *testing.T) {
		info := protocol.NewDeviceInfo("映屏", "AA:BB:CC:DD:EE:FF")
		a := NewWithInterface("映屏", 7000, info, "not an interface")
		a.watchInterval = time.Hour
		a.watchInterface = func() (<-chan struct{}, func()) { return nil, func() {} }
		a.register = func(string, string, string, int, []string, []net.Interface) (serviceServer, error) {
			t.Fatal("registered a service with an invalid interface selector")
			return nil, nil
		}
		if err := a.Start(); err != nil {
			t.Fatalf("Start with invalid selector: %v", err)
		}
		defer a.Stop()
		st := a.Status()
		if st.Advertising || st.AirPlay || st.RAOP || !st.Watching || !st.Retrying {
			t.Fatalf("invalid selector status = %+v, want watching + retrying, not advertising", st)
		}
		if !strings.Contains(st.LastError, "interface selector") {
			t.Fatalf("invalid selector LastError = %q", st.LastError)
		}
		if st.Attempts != 1 || st.ConsecutiveFailures != 1 {
			t.Fatalf("invalid selector attempts=%d failures=%d, want 1/1", st.Attempts, st.ConsecutiveFailures)
		}
	})
}

// Status after Stop can be followed by a fresh Start with a clean history.
func TestStartAfterStopResetsStatusHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, f := newWatchdogTestAdvertiser()
		f.setError(errors.New("no LAN"))
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		a.Stop()
		if st := a.Status(); st.Attempts != 1 || st.LastError == "" || st.Watching || st.Retrying {
			t.Fatalf("stopped status after failure = %+v", st)
		}
		f.setError(nil)
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		defer a.Stop()
		st := a.Status()
		if st.Attempts != 1 || st.ConsecutiveFailures != 0 || st.LastError != "" || !st.Advertising || !st.LastSuccess.After(time.Time{}) {
			t.Fatalf("restarted status = %+v, want a clean successful attempt", st)
		}
	})
}

// Status has a stable JSON contract for the state control reply: empty
// optional fields and zero timestamps are omitted, address lists are always arrays.
func TestStatusJSON(t *testing.T) {
	a := testAdvertiser(false)
	data, err := json.Marshal(a.Status())
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"advertising", "watching", "ipv4", "ipv6", "airplay", "raop", "retrying", "consecutiveFailures", "attempts"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("status JSON missing %q: %s", key, data)
		}
	}
	for _, key := range []string{"interface", "interfaceIndex", "lastError", "raopError", "lastAttempt", "lastSuccess"} {
		if _, ok := decoded[key]; ok {
			t.Errorf("status JSON includes empty %q: %s", key, data)
		}
	}
	if v4, ok := decoded["ipv4"].([]any); !ok || len(v4) != 0 {
		t.Errorf("ipv4 = %#v, want empty array", decoded["ipv4"])
	}

	// A populated status keeps its addresses and timestamps.
	a.lastLAN = lanInterface{iface: net.Interface{Index: 7, Name: "Wi-Fi"}, ipv4: "192.168.1.20", ipv6: "2001:db8::20"}
	a.lastAttempt = time.Unix(100, 0).UTC()
	a.lastSuccess = time.Unix(100, 0).UTC()
	a.lastError = "boom"
	a.consecutiveFailures = 2
	a.stop = make(chan struct{})
	data, err = json.Marshal(a.Status())
	if err != nil {
		t.Fatal(err)
	}
	var st Status
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if st.Interface != "Wi-Fi" || st.InterfaceIndex != 7 || !slices.Equal(st.IPv4, []string{"192.168.1.20"}) ||
		!slices.Equal(st.IPv6, []string{"2001:db8::20"}) || st.LastError != "boom" || !st.Retrying ||
		st.ConsecutiveFailures != 2 || !st.LastAttempt.Equal(time.Unix(100, 0)) || !st.LastSuccess.Equal(time.Unix(100, 0)) {
		t.Fatalf("status round trip = %+v", st)
	}
}

// parseTXT decodes DNS-SD TXT wire format into a map.
func parseTXT(b []byte) (map[string]string, bool) {
	out := make(map[string]string)
	for len(b) > 0 {
		n := int(b[0])
		if n == 0 || 1+n > len(b) {
			return nil, false
		}
		kv := string(b[1 : 1+n])
		b = b[1+n:]
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		} else {
			out[kv] = ""
		}
	}
	return out, true
}
