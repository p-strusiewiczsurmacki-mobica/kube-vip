package cluster

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kube-vip/kube-vip/pkg/kubevip"
	"github.com/kube-vip/kube-vip/pkg/vip"
)

func TestARPHealthCheckLoop_RelinquishesAfterThreshold(t *testing.T) {
	t.Parallel()

	statuses := []int{
		http.StatusServiceUnavailable,
		http.StatusOK,
		http.StatusServiceUnavailable,
		http.StatusServiceUnavailable,
	}

	var checks atomic.Int32
	handler := func(w http.ResponseWriter, _ *http.Request) {
		i := int(checks.Add(1)) - 1
		if i >= len(statuses) {
			i = len(statuses) - 1
		}
		w.WriteHeader(statuses[i])
	}
	healthcheck := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(healthcheck.Close)

	cfg := newARPHealthCheckConfig(healthcheck.URL)
	cfg.ControlPlaneHealthCheck.FailureThreshold = 2
	c, err := InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relinquished := make(chan struct{})
	go c.healthCheckLoop(ctx, cfg, arpHealthCheckCallbacks(func() { close(relinquished) }, func() {}))

	select {
	case <-relinquished:
		if got := int(checks.Load()); got != len(statuses) {
			t.Fatalf("health checks before relinquishing = %d, want %d", got, len(statuses))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("leadership was not relinquished after health check failures")
	}
}

func TestARPHealthCheckLoop_StopsOnContextCancel(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	handler := func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}
	healthcheck := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(healthcheck.Close)

	cfg := newARPHealthCheckConfig(healthcheck.URL)
	c, err := InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relinquished := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		c.healthCheckLoop(ctx, cfg, arpHealthCheckCallbacks(func() { relinquished <- struct{}{} }, func() {}))
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("health check did not start")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("health check did not stop after context cancellation")
	}

	select {
	case <-relinquished:
		t.Fatal("health check relinquished leadership after context cancellation")
	default:
	}
}

func TestARPHealthCheckLoop_DoesNotRelinquishWhenCancelledAtThreshold(t *testing.T) {
	t.Parallel()

	healthcheck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(healthcheck.Close)

	cfg := newARPHealthCheckConfig(healthcheck.URL)
	c, err := InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var failures atomic.Int32
	callbacks := &healthcheckCallbacks{
		onHealthy: func() {},
		// The threshold is reached in the same tick that shutdown cancels the context.
		onUnhealthy: func(thresholdReached bool) bool {
			if thresholdReached {
				cancel()
			}
			return thresholdReached
		},
		onExit:    func(context.Context) {},
		onFailure: func() { failures.Add(1) },
	}

	done := make(chan struct{})
	go func() {
		c.healthCheckLoop(ctx, cfg, callbacks)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("health check loop did not stop")
	}
	if n := failures.Load(); n != 0 {
		t.Fatalf("onFailure called %d time(s) after the context was cancelled, want 0", n)
	}
}

func newARPHealthCheckConfig(url string) *kubevip.Config {
	return &kubevip.Config{
		EnableARP:          true,
		EnableControlPlane: true,
		ControlPlaneHealthCheck: kubevip.HealthCheck{
			Address:          url,
			PeriodSeconds:    1,
			TimeoutSeconds:   2,
			FailureThreshold: 1,
		},
	}
}

type bgpCall struct {
	ctx context.Context
	// ctxErr is ctx.Err() at call time; the caller may cancel ctx after the call returns.
	ctxErr       error
	addr, object string
}

type fakeBGP struct {
	order              *[]string
	addErr, delErr     error
	addCalls, delCalls []bgpCall
}

func (b *fakeBGP) AddHost(ctx context.Context, addr, object string) error {
	*b.order = append(*b.order, "AddHost")
	b.addCalls = append(b.addCalls, bgpCall{ctx: ctx, ctxErr: ctx.Err(), addr: addr, object: object})
	return b.addErr
}

func (b *fakeBGP) DelHost(ctx context.Context, addr, object string) error {
	*b.order = append(*b.order, "DelHost")
	b.delCalls = append(b.delCalls, bgpCall{ctx: ctx, ctxErr: ctx.Err(), addr: addr, object: object})
	return b.delErr
}

type addIPCall struct {
	precheck, skipDAD bool
	minLifetime       []int
}

type fakeNetwork struct {
	vip.Network
	order              *[]string
	cidr, ip           string
	addIPErr, delIPErr error
	addIPCalls         []addIPCall
}

func (n *fakeNetwork) CIDR() string {
	*n.order = append(*n.order, "CIDR")
	return n.cidr
}

func (n *fakeNetwork) IP() string { return n.ip }

func (n *fakeNetwork) AddIP(precheck, skipDAD bool, minLifetime ...int) (bool, error) {
	*n.order = append(*n.order, "AddIP")
	n.addIPCalls = append(n.addIPCalls, addIPCall{precheck, skipDAD, minLifetime})
	return n.addIPErr == nil, n.addIPErr
}

func (n *fakeNetwork) DeleteIP() (bool, error) {
	*n.order = append(*n.order, "DeleteIP")
	return n.delIPErr == nil, n.delIPErr
}

type bgpCallbackTest struct {
	*healthcheckCallbacks
	bgp     fakeBGP
	network fakeNetwork
	order   []string
}

func newBGPCallbackTest(t *testing.T, ctx context.Context, gateVIP bool, startLog func()) *bgpCallbackTest {
	t.Helper()
	f := &bgpCallbackTest{}
	f.bgp.order = &f.order
	f.network = fakeNetwork{order: &f.order, cidr: "192.0.2.10/32", ip: "192.0.2.10"}
	cfg := &kubevip.Config{NodeName: "node-1", ControlPlaneHealthCheck: kubevip.HealthCheck{GateVIP: gateVIP}}
	f.healthcheckCallbacks = bgpHealthCheckCallbacks(ctx, cfg, &f.bgp, &f.network, startLog)
	f.wantCalls(t, "CIDR")
	if startLog == nil && f.startLog != nil {
		t.Error("expected nil startLog")
	}
	t.Cleanup(func() {
		for _, call := range f.network.addIPCalls {
			if call.precheck || call.skipDAD || len(call.minLifetime) != 0 {
				t.Errorf("AddIP called with %+v, want AddIP(false, false)", call)
			}
		}
		for _, call := range slices.Concat(f.bgp.addCalls, f.bgp.delCalls) {
			if call.addr != f.network.cidr || call.object != cfg.NodeName {
				t.Errorf("BGP call arguments = (%q, %q), want (%q, %q)", call.addr, call.object, f.network.cidr, cfg.NodeName)
			}
		}
		for _, call := range f.bgp.addCalls {
			if call.ctx != ctx {
				t.Error("AddHost received a different context")
			}
		}
	})
	return f
}

// wantCalls checks the operations since the last assertion, in order.
func (f *bgpCallbackTest) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.order, want) {
		t.Fatalf("calls = %v, want %v", f.order, want)
	}
	f.order = nil
}

func (f *bgpCallbackTest) unhealthy(t *testing.T, thresholdReached bool) {
	t.Helper()
	if f.onUnhealthy(thresholdReached) {
		t.Fatalf("onUnhealthy(%t) returned true", thresholdReached)
	}
}

func TestBGPHealthCheckCallbacks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		gateVIP, healthy bool
		want             []string
	}{
		{"announce", false, true, []string{"AddHost"}},
		{"add VIP before announce", true, true, []string{"AddIP", "AddHost"}},
		{"initial unhealthy", false, false, nil},
		{"initial unhealthy removes VIP", true, false, []string{"DeleteIP"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBGPCallbackTest(t, t.Context(), tc.gateVIP, nil)
			if tc.healthy {
				f.onHealthy()
			} else {
				f.unhealthy(t, false)
			}
			f.wantCalls(t, tc.want...)
		})
	}

	t.Run("retry VIP add", func(t *testing.T) {
		t.Parallel()
		f := newBGPCallbackTest(t, t.Context(), true, nil)
		f.network.addIPErr = errors.New("add VIP failed")
		f.onHealthy()
		f.wantCalls(t, "AddIP")
		f.network.addIPErr = nil
		f.onHealthy()
		f.wantCalls(t, "AddIP", "AddHost")
		f.onHealthy()
		f.wantCalls(t)
	})

	t.Run("retry announce", func(t *testing.T) {
		t.Parallel()
		f := newBGPCallbackTest(t, t.Context(), false, nil)
		f.bgp.addErr = errors.New("announce failed")
		f.onHealthy()
		f.wantCalls(t, "AddHost")
		f.bgp.addErr = nil
		f.onHealthy()
		f.wantCalls(t, "AddHost")
		f.onHealthy()
		f.wantCalls(t)
	})

	t.Run("announce after withdraw", func(t *testing.T) {
		t.Parallel()
		f := newBGPCallbackTest(t, t.Context(), false, nil)
		f.onHealthy()
		f.unhealthy(t, true)
		f.onHealthy()
		f.wantCalls(t, "AddHost", "DelHost", "AddHost")
		if f.bgp.delCalls[0].ctx != t.Context() {
			t.Error("DelHost received a different context on withdraw")
		}
	})

	t.Run("keep VIP until withdraw succeeds", func(t *testing.T) {
		t.Parallel()
		f := newBGPCallbackTest(t, t.Context(), true, nil)
		f.onHealthy()
		f.wantCalls(t, "AddIP", "AddHost")
		f.unhealthy(t, false)
		f.wantCalls(t)
		f.bgp.delErr = errors.New("withdraw failed")
		f.unhealthy(t, true)
		f.wantCalls(t, "DelHost")
		f.bgp.delErr = nil
		f.network.delIPErr = errors.New("delete VIP failed")
		f.unhealthy(t, true)
		f.wantCalls(t, "DelHost", "DeleteIP")
		f.network.delIPErr = nil
		f.unhealthy(t, true)
		f.wantCalls(t, "DeleteIP")
	})

	t.Run("logging and failure callbacks", func(t *testing.T) {
		t.Parallel()
		logs := 0
		f := newBGPCallbackTest(t, t.Context(), true, func() { logs++ })
		f.onFailure()
		if logs != 0 {
			t.Fatal("startLog called before explicit invocation")
		}
		f.startLog()
		if logs != 1 {
			t.Fatalf("startLog calls = %d, want 1", logs)
		}
		f.wantCalls(t)
	})
}

func TestBGPHealthCheckCallbacksExit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		announce, withdraw bool
		delErr             error
		want               []string
	}{
		{name: "before announce"},
		{name: "announced", announce: true, want: []string{"DelHost"}},
		{name: "withdraw error", announce: true, delErr: errors.New("withdraw failed"), want: []string{"DelHost"}},
		{name: "already withdrawn", announce: true, withdraw: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBGPCallbackTest(t, t.Context(), false, nil)
			if tc.announce {
				f.onHealthy()
				f.wantCalls(t, "AddHost")
			}
			if tc.withdraw {
				f.unhealthy(t, true)
				f.wantCalls(t, "DelHost")
			}
			f.bgp.delErr = tc.delErr
			f.onExit(t.Context())
			f.wantCalls(t, tc.want...)
		})
	}
}

func TestBGPHealthCheckLoop_WithdrawsOnExit(t *testing.T) {
	t.Parallel()

	var checks atomic.Int32
	nextProbe := make(chan struct{})
	healthcheck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch checks.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusOK)
		case 3:
			// Both previous probes and their callbacks have finished.
			close(nextProbe)
			<-r.Context().Done()
		}
	}))
	t.Cleanup(healthcheck.Close)

	cfg := &kubevip.Config{
		EnableBGP:          true,
		EnableControlPlane: true,
		NodeName:           "node-1",
		ControlPlaneHealthCheck: kubevip.HealthCheck{
			Address:          healthcheck.URL,
			PeriodSeconds:    1,
			TimeoutSeconds:   2,
			FailureThreshold: 1,
			GateVIP:          true,
		},
	}
	c, err := InitCluster(cfg, true, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var calls []string
	bgp := &fakeBGP{order: &calls}
	network := &fakeNetwork{order: &calls, cidr: "192.0.2.10/32", ip: "192.0.2.10"}
	callbacks := bgpHealthCheckCallbacks(ctx, cfg, bgp, network, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.healthCheckLoop(ctx, cfg, callbacks)
	}()

	select {
	case <-nextProbe:
	case <-time.After(5 * time.Second):
		t.Fatal("health check loop did not finish the unhealthy and healthy probes")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("health check loop did not stop after cancellation")
	}

	want := []string{"CIDR", "DeleteIP", "AddIP", "AddHost", "DelHost"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}

	// The loop context is cancelled by now, so the withdraw must get a different,
	// live context from the loop.
	if len(bgp.delCalls) != 1 {
		t.Fatalf("DelHost calls = %d, want 1", len(bgp.delCalls))
	}
	exitCtx := bgp.delCalls[0].ctx
	if exitCtx == ctx {
		t.Error("onExit withdrew the route with the loop context, want a fresh context")
	}
	if err := bgp.delCalls[0].ctxErr; err != nil {
		t.Errorf("onExit called DelHost with a done context: %v", err)
	}
}
