// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package lawfulintercept

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/omec-project/amf/factory"
	"github.com/omec-project/util/li/store"
	"github.com/omec-project/util/li/types"
	"github.com/omec-project/util/li/x1"
)

// awaitReport waits for a report carrying want to reach the stub.
//
// Start-up reports are dispatched asynchronously: Notify is a synchronous mTLS round trip bounded
// only by its own 10s timeout, and Init runs inline in the network function's Start — before NGAP,
// before the SBI, before NRF registration. Sent synchronously, a report to an unreachable ADMF
// would delay every start-up of an LI-provisioned AMF, which is distinguishable from one that is
// not LI-provisioned by anyone who can see when it starts serving.
func (a *admfStub) awaitReport(t *testing.T, want string) string {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		joined := strings.Join(a.received(), "\n")
		if strings.Contains(joined, want) {
			return joined
		}

		if time.Now().After(deadline) {
			return joined
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// TestUnreadableKeepaliveWindowStopsInterceptionAndTellsTheADMF: the window is read inside
// Init, where the fault channel exists. Read before Init, the refusal would have to be made by
// returning from the network function's own start-up, and nothing could tell the provisioning
// function why. Read inside Init, the refusal costs interception and nothing else, and the one
// party who needs to know that this element is not intercepting is told: no interrogation
// reveals it, since an element holding no tasking answers every query successfully and looks
// exactly like one nobody has tasked.
func TestUnreadableKeepaliveWindowStopsInterceptionAndTellsTheADMF(t *testing.T) {
	cert, key, ca := liPKI(t)
	admf := newADMFStub(t)
	t.Cleanup(func() { active.Store(nil) })

	err := Init(Config{
		NEID:     testNEID,
		X1Listen: testX1Listen,
		MDF2:     testAgencyAddr,
		Cert:     cert, Key: key, CACert: ca,
		AdmfURL: admf.srv.URL, AdmfID: testADMFID,
		// The typo this exists for: seconds meant, no unit given.
		KeepaliveTimeout: "30",
	})
	if err == nil {
		t.Fatal("Init accepted a keepalive window it cannot read; a deployment that asked " +
			"for the fail-safe would hold tasking nothing will ever reclaim")
	}

	if sub := active.Load(); sub != nil {
		t.Error("interception was started despite the refusal")
	}

	joined := admf.awaitReport(t, "invalidConfig")
	if joined == "" {
		t.Fatal("nothing was reported to the ADMF; an element that is not intercepting " +
			"because it could not read its own configuration is in a state no interrogation reveals")
	}
	if !strings.Contains(joined, "invalidConfig") {
		t.Errorf("the report does not carry invalidConfig:\n%s", joined)
	}
	// NE-level, and naming no target or warrant — there are none, and the rule holds
	// regardless.
	if strings.Contains(joined, "30") && strings.Contains(joined, "keepaliveTimeout=") {
		t.Errorf("the report echoes the operator's value back on the LI channel:\n%s", joined)
	}
}

// TestTheKeepaliveProcedureRunsByDefault: TS 103 221-1 clause 6.6.2 enables keepalives
// "by default (with no prior agreement)", so an element configured with no keepalive
// settings runs the procedure on the clause's timers rather than holding tasking an ADMF
// that has gone away can never withdraw.
func TestTheKeepaliveProcedureRunsByDefault(t *testing.T) {
	sub := initWithKeepalive(t, Config{})

	if sub.keepalive == nil {
		t.Fatal("no keepalive procedure runs on an element whose configuration says nothing " +
			"about one; clause 6.6.2 enables it by default")
	}
	if *sub.keepalive != (x1.KeepaliveProcedure{}) {
		t.Errorf("the procedure is %+v, want the clause defaults (zero timers)", *sub.keepalive)
	}
}

// TestADisabledKeepaliveStartsNothing: an operator who agreed with the agency that there
// are no keepalives says so, and the element runs no procedure.
func TestADisabledKeepaliveStartsNothing(t *testing.T) {
	sub := initWithKeepalive(t, Config{KeepaliveDisabled: true, KeepaliveTimeout: "30s"})

	if sub.keepalive != nil {
		t.Errorf("a keepalive procedure %+v runs although the configuration disabled it", *sub.keepalive)
	}
}

// TestKeepaliveTimersAreTheOperatorsOwn: keepaliveTimeout is TIME_P2, the silence after
// which the fault is reported, and the other keys set the remaining timers.
func TestKeepaliveTimersAreTheOperatorsOwn(t *testing.T) {
	sub := initWithKeepalive(t, Config{
		KeepaliveTimeout: "30m", KeepaliveTimeP1: "2m", KeepaliveTimeP3: "4h",
		KeepaliveRetainTasking: true,
	})

	want := x1.KeepaliveProcedure{
		TimeP2: 30 * time.Minute, TimeP1: 2 * time.Minute, TimeP3: 4 * time.Hour,
		RetainTasking: true,
	}
	if sub.keepalive == nil || *sub.keepalive != want {
		t.Errorf("the procedure is %+v, want %+v", sub.keepalive, want)
	}
}

// TestAQuietADMFIsToldKeepalivesStopped: the procedure's reports travel on the fault
// channel. With the timers at their floor and no X1 request arriving, the ADMF receives the
// clause 6.6.2 fault report — which it cannot if the reporter is not wired into the server.
func TestAQuietADMFIsToldKeepalivesStopped(t *testing.T) {
	admf := newADMFStub(t)
	initWithKeepalive(t, Config{
		AdmfURL: admf.srv.URL, AdmfID: testADMFID,
		KeepaliveTimeout: "1s", KeepaliveTimeP1: "1s", KeepaliveTimeP3: "1s",
	})

	joined := admf.awaitReport(t, x1.NEIssueKeepalivesMissing)
	if !strings.Contains(joined, x1.NEIssueKeepalivesMissing) {
		t.Errorf("no keepalive fault reached the ADMF after TIME_P2 passed in silence:\n%s", joined)
	}
}

// initWithKeepalive starts interception with cfg's keepalive and reporting settings and
// returns the subsystem it started.
func initWithKeepalive(t *testing.T, cfg Config) *subsystem {
	t.Helper()

	cert, key, ca := liPKI(t)
	t.Cleanup(func() { active.Store(nil) })

	cfg.NEID, cfg.AdmfID, cfg.X1Listen, cfg.MDF2 = testNEID, testADMFID, testX1Listen, testAgencyAddr
	cfg.Cert, cfg.Key, cfg.CACert = cert, key, ca
	if err := Init(cfg); err != nil {
		t.Fatalf("Init: %v", err)
	}
	sub := active.Load()
	if sub == nil {
		t.Fatal("interception did not start")
	}

	return sub
}

// TestASubFloorKeepaliveWindowStopsInterceptionRatherThanTheProcess covers a configuration
// mistake that would otherwise cost the network function.
//
// "1ns" is a well-formed Go duration, so it passes the chart's regex — ns is a unit —
// and it is positive. The fail-safe window is then halved to produce the watchdog's tick
// interval, and integer division reaches zero: time.NewTicker panics, on a goroutine, and
// the AMF goes down. An element that terminates under an LI misconfiguration when one
// without interception configured does not is distinguishable to anybody who can see
// whether it is running — which is the class of leak this whole capability exists to
// prevent, arrived at from the configuration file.
//
// The policy is the one applied to an unreadable window: interception does not start, the
// ADMF is told, and the network function serves.
func TestASubFloorKeepaliveWindowStopsInterceptionRatherThanTheProcess(t *testing.T) {
	cert, key, ca := liPKI(t)
	admf := newADMFStub(t)
	t.Cleanup(func() { active.Store(nil) })

	err := Init(Config{
		NEID:     testNEID,
		X1Listen: testX1Listen,
		MDF2:     testAgencyAddr,
		Cert:     cert, Key: key, CACert: ca,
		AdmfURL: admf.srv.URL, AdmfID: testADMFID,
		KeepaliveTimeout: "1ns",
	})
	if err == nil {
		t.Fatal("Init accepted a fail-safe window shorter than the watchdog can measure")
	}

	if sub := active.Load(); sub != nil {
		t.Error("interception was started despite the refusal")
	}

	joined := admf.awaitReport(t, "invalidConfig")
	if !strings.Contains(joined, "invalidConfig") {
		t.Errorf("the refusal was not reported to the ADMF:\n%s", joined)
	}
}

// TestTheWatchdogRefusesAWindowItCannotMeasure is the same guard one layer down, where
// the tick interval is computed.
//
// The callers check their configured value and report it, which is where an operator's
// mistake should be caught. But 1ns satisfies "timeout must be > 0" and still halves to a
// zero tick, so the library must not panic on it either. It returns instead: no watchdog,
// rather than a process.
func TestTheWatchdogRefusesAWindowItCannotMeasure(t *testing.T) {
	srv := x1.NewServer(store.New(), testNEID)

	done := make(chan struct{})
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("the fail-safe watchdog panicked on a sub-floor window: %v", r)
			}
			close(done)
		}()
		srv.WatchKeepalive(x1.KeepaliveProcedure{TimeP2: time.Nanosecond}, nil)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WatchKeepalive did not return for a window below the floor")
	}
}

// TestNoX1ListenAddressStopsInterceptionAndTellsTheADMF covers the configuration mistake that
// would produce a *working* element nobody can provision.
//
// `Listen(ctx, "tcp", "")` does not fail. It binds every interface at an OS-selected ephemeral
// port, so with `x1Listen` absent — misspelled, or templated from a value that rendered
// empty — interception would start, `active` would be set, and the element would wait for
// tasking on a port the ADMF has no way to learn. Every X1 request it should receive goes to a
// closed port on the configured one instead, and from outside, an element holding no tasking is
// indistinguishable from one nobody has tasked: it answers interrogation successfully and reports
// nothing wrong. The mistake only surfaces when a warrant that was supposed to be running turns
// out never to have arrived.
//
// The policy is the one the other configuration refusals take: interception does not start, the
// ADMF is told over the channel that exists for exactly this, and the network function serves
// traffic — an element that terminates over its LI configuration is distinguishable from one that
// has none.
func TestNoX1ListenAddressStopsInterceptionAndTellsTheADMF(t *testing.T) {
	cert, key, ca := liPKI(t)
	admf := newADMFStub(t)
	t.Cleanup(func() { active.Store(nil) })

	err := Init(Config{
		NEID: testNEID,
		// x1Listen absent. This is the whole fixture.
		MDF2: testAgencyAddr,
		Cert: cert, Key: key, CACert: ca,
		AdmfURL: admf.srv.URL, AdmfID: testADMFID,
	})
	if !errors.Is(err, errNoX1Listen) {
		t.Fatalf("Init returned %v, want errNoX1Listen — an empty address binds successfully on "+
			"an unpredictable port, so nothing further down will ever report it", err)
	}

	if active.Load() != nil {
		t.Error("interception was started, which is what makes an unprovisionable element look " +
			"healthy")
	}

	joined := admf.awaitReport(t, "invalidConfig")
	if !strings.Contains(joined, "invalidConfig") {
		t.Errorf("the refusal was not reported to the ADMF, which is the one party that needs to "+
			"know this element cannot be provisioned:\n%s", joined)
	}
}

// TestNoADMFIdentifierStartsNoX1Listener: without admfId, X1 would accept tasking from any peer
// whose LI certificate binds its own identifier — another network element's included — and no
// report could be addressed to the ADMF. Interception does not start, so nothing listens on the
// configured X1 address. Every other setting is valid, so it is the missing identifier alone
// that keeps the listener down.
func TestNoADMFIdentifierStartsNoX1Listener(t *testing.T) {
	cert, key, ca := liPKI(t)
	admf := newADMFStub(t)
	t.Cleanup(func() { active.Store(nil) })

	// A free port, released again so Init would be able to bind it.
	probe, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	if err = probe.Close(); err != nil {
		t.Fatal(err)
	}

	err = Init(Config{
		NEID: testNEID, X1Listen: addr, MDF2: testAgencyAddr,
		Cert: cert, Key: key, CACert: ca,
		AdmfURL: admf.srv.URL,
		// admfId absent. This is the whole fixture.
	})
	if !errors.Is(err, errNoADMFIdentifier) {
		t.Errorf("Init without an ADMF identifier returned %v, want errNoADMFIdentifier", err)
	}
	if active.Load() != nil {
		t.Error("interception is running without an ADMF identifier")
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", addr)
	if err == nil {
		_ = conn.Close()
		t.Errorf("something is listening on the X1 address %s: an element with no ADMF "+
			"identifier would take tasking from any certified peer", addr)
	}
}

// TestARefusedLiBlockStopsInterception: a li block the strict decode refused reaches Init through
// ConfigFromFactory, and Init starts nothing, whatever the keys that did decode say: they are
// not trustworthy as a set. The ADMF is told. The control is the same block, not refused, which
// starts; without it a configuration that could not start anyway would pass.
func TestARefusedLiBlockStopsInterception(t *testing.T) {
	refusal := errors.New("li: unknown key keepaliveTimout")
	for _, tc := range []struct {
		name    string
		refused error
	}{{"not refused", nil}, {"refused", refusal}} {
		t.Run(tc.name, func(t *testing.T) {
			cert, key, ca := liPKI(t)
			admf := newADMFStub(t)
			t.Cleanup(func() { active.Store(nil) })

			err := Init(ConfigFromFactory(&factory.Li{
				NEID: testNEID, X1Listen: testX1Listen, MDF2: testAgencyAddr,
				Cert: cert, Key: key, CACert: ca,
				AdmfURL: admf.srv.URL, AdmfID: testADMFID,
			}, tc.refused))

			if tc.refused == nil {
				if err != nil || active.Load() == nil {
					t.Fatalf("the block that was not refused did not start interception (%v), so the "+
						"refusal below proves nothing", err)
				}
				return
			}
			if !errors.Is(err, refusal) {
				t.Errorf("Init returned %v, want the block's refusal", err)
			}
			if active.Load() != nil {
				t.Error("interception was started from a li block the decode refused")
			}
			if joined := admf.awaitReport(t, "invalidConfig"); !strings.Contains(joined, "invalidConfig") {
				t.Errorf("the ADMF was not told interception did not start:\n%s", joined)
			}
		})
	}
}

// TestAnMDF2ThatCannotBeDeliveredToIsNotUsed: the configured MDF2 serves a task that names no
// destination, so one this element cannot deliver to would let such a task be acknowledged and
// held as running while every record it produced failed. Interception still starts — a task
// naming its own destinations needs no MDF2 — the ADMF is told, and a task naming no destination
// is refused. The usable address is the control.
func TestAnMDF2ThatCannotBeDeliveredToIsNotUsed(t *testing.T) {
	for _, tc := range []struct {
		name, mdf2 string
		usable     bool
	}{
		{"a host and a port", testAgencyAddr, true},
		{"no port", "mdf.example.org", false},
		{"port zero", "192.0.2.9:0", false},
		{"no host", ":7777", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cert, key, ca := liPKI(t)
			admf := newADMFStub(t)
			t.Cleanup(func() { active.Store(nil) })

			if err := Init(Config{
				NEID: testNEID, X1Listen: testX1Listen, MDF2: tc.mdf2,
				Cert: cert, Key: key, CACert: ca,
				AdmfURL: admf.srv.URL, AdmfID: testADMFID,
			}); err != nil {
				t.Fatalf("Init: %v: an MDF2 must not stop interception for tasks that name their "+
					"own destinations", err)
			}
			sub := active.Load()
			if sub == nil {
				t.Fatal("interception did not start")
			}

			err := sub.canApplyHere(types.InterceptTask{
				XID:      testSubstitutionXID,
				Targets:  []types.TargetIdentifier{{Type: types.TargetSUPI, Value: testTargetSUPI}},
				Products: []types.ProductType{types.ProductIRI},
				State:    types.TaskActive,
			})
			if tc.usable {
				if err != nil {
					t.Errorf("with MDF2 %q, a task naming no destination was refused: %v", tc.mdf2, err)
				}
				return
			}
			if err == nil {
				t.Errorf("with MDF2 %q, a task naming no destination was accepted, though nothing "+
					"it produced could be delivered", tc.mdf2)
			}
			if joined := admf.awaitReport(t, "invalidConfig"); !strings.Contains(joined, "invalidConfig") {
				t.Errorf("the ADMF was not told the configured MDF2 cannot be used:\n%s", joined)
			}
		})
	}
}
