// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package lawfulintercept

import (
	"crypto/tls"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omec-project/util/li/x1"
)

// A tlsMinVersion the element cannot read keeps interception from starting, rather than leave
// the default floor in force under a setting the operator believes says otherwise, and the ADMF
// is told, on the default floor.
func TestAnUnreadableTLSMinVersionKeepsInterceptionFromStarting(t *testing.T) {
	for _, v := range []string{"1.1", "1.0", "TLS1.4", "13", "yes"} {
		t.Run(v, func(t *testing.T) {
			cert, key, ca := liPKI(t)
			admf := newADMFStub(t)
			t.Cleanup(func() { active.Store(nil) })

			err := Init(Config{
				NEID: testNEID, X1Listen: testX1Listen, MDF2: testAgencyAddr,
				Cert: cert, Key: key, CACert: ca,
				AdmfURL: admf.srv.URL, AdmfID: testADMFID,
				TLSMinVersion: v,
			})
			if err == nil {
				t.Fatalf("Init accepted tlsMinVersion %q", v)
			}
			if active.Load() != nil {
				t.Error("interception is running after a refused initialisation")
			}
			if joined := awaitReport(t, admf, x1.NEIssueInvalidConfig); !strings.Contains(joined, x1.NEIssueInvalidConfig) {
				t.Errorf("the ADMF was not told the configuration was refused:\n%s", joined)
			}
		})
	}
}

// The floor reaches the element's connections. An ADMF that speaks only TLS 1.2 gets the
// start-up report when tlsMinVersion is "1.2", and is refused at the handshake on the default.
func TestTheTLSFloorReachesTheReportsToTheADMF(t *testing.T) {
	start := func(t *testing.T, floor string) (*admfStub, *atomic.Int32) {
		t.Helper()

		var hellos atomic.Int32
		admf := newADMFStub(t, func(c *tls.Config) {
			c.MaxVersion = tls.VersionTLS12
			c.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
				hellos.Add(1)
				return nil, nil
			}
		})
		initWithKeepalive(t, Config{AdmfURL: admf.srv.URL, AdmfID: testADMFID, TLSMinVersion: floor})

		return admf, &hellos
	}

	t.Run("1.2 admits it", func(t *testing.T) {
		admf, _ := start(t, "1.2")
		if joined := awaitReport(t, admf, x1.NEIssueTaskingAbsent); !strings.Contains(joined, x1.NEIssueTaskingAbsent) {
			t.Errorf("a TLS 1.2 ADMF did not get the start-up report with tlsMinVersion \"1.2\":\n%s", joined)
		}
	})

	t.Run("the default refuses it", func(t *testing.T) {
		admf, hellos := start(t, "")
		deadline := time.Now().Add(10 * time.Second)
		for hellos.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if hellos.Load() == 0 {
			t.Fatal("the element never tried to report to the ADMF")
		}
		// Long enough for a request that got through the handshake to reach the handler.
		time.Sleep(200 * time.Millisecond)
		if got := admf.received(); len(got) != 0 {
			t.Errorf("a TLS 1.2 ADMF received %d reports on the default TLS 1.3 floor", len(got))
		}
	})
}
