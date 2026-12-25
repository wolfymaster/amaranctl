package main

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func shorten(t *testing.T, d *time.Duration, to time.Duration) {
	t.Helper()
	old := *d
	*d = to
	t.Cleanup(func() { *d = old })
}

func TestConnRelease(t *testing.T) {
	shorten(t, &dropGrace, 50*time.Millisecond)
	for name, tc := range map[string]struct {
		dropAfter time.Duration // negative: never
		dropping  bool
		calls     int
	}{
		"healthy":          {-1, false, 1},
		"failed":           {-1, true, 1},
		"dropped":          {0, false, 0},
		"drop in progress": {10 * time.Millisecond, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := newConnState()
			switch {
			case tc.dropAfter == 0:
				c.markDown()
			case tc.dropAfter > 0:
				time.AfterFunc(tc.dropAfter, c.markDown)
			}
			calls := 0
			for range 2 { // the second release must do nothing
				c.release(tc.dropping, func() error { calls++; return nil })
			}
			if calls != tc.calls {
				t.Errorf("disconnected %d times", calls)
			}
		})
	}
}

func TestConnReleasePanic(t *testing.T) {
	newConnState().release(false, func() error { panic("released twice") })
}

func TestForeignProxies(t *testing.T) {
	f := foreignProxies{}
	f.note("A", false, errOtherMesh)
	f.note("B", false, errLinkDropped)
	f.note("C", true, errOtherMesh)
	f.note("D", false, nil)
	if !reflect.DeepEqual(f, foreignProxies{"A": true}) {
		t.Errorf("%v", f)
	}
}

// testProxy is a proxyLink that records the PDUs it writes.
func testProxy(t *testing.T) (*proxyLink, *[][]byte) {
	t.Helper()
	k, err := newMeshKeys(make([]byte, 16), bytes.Repeat([]byte{1}, 16))
	if err != nil {
		t.Fatal(err)
	}
	p := newProxyLink(newConnState(), k, func() error { return nil })
	p.maxLen = 100
	var wrote [][]byte
	p.writeSeg = func(b []byte) error {
		wrote = append(wrote, b)
		if b[0]&0x3F == proxyTypeProxyConfig {
			signal(p.cfgStatus) // so that nothing waits for it
		}
		return nil
	}
	return p, &wrote
}

func beacon(networkID []byte, iv uint32) []byte {
	return cat([]byte{proxyTypeBeacon, 1, 0}, networkID, be32(iv), make([]byte, 8))
}

func TestWritePanicIsDrop(t *testing.T) {
	p, _ := testProxy(t)
	p.writeSeg = func([]byte) error {
		var op *config
		_ = op.Seq
		return nil
	}
	if err := p.write([]byte{0, 1}); !errors.Is(err, errLinkDropped) {
		t.Errorf("err %v", err)
	}
}

func TestWriteAfterDrop(t *testing.T) {
	p, wrote := testProxy(t)
	p.conn.markDown()
	if err := p.write([]byte{0, 1}); !errors.Is(err, errLinkDropped) || len(*wrote) != 0 {
		t.Errorf("err %v wrote %d", err, len(*wrote))
	}
}

// A write that hangs fails, and sends nothing more if it ever comes back.
func TestWriteHangs(t *testing.T) {
	shorten(t, &writeWait, 10*time.Millisecond)
	p, _ := testProxy(t)
	p.maxLen = 5
	segs := make(chan struct{}, 10)
	release := make(chan struct{})
	p.writeSeg = func([]byte) error { segs <- struct{}{}; <-release; return nil }
	if err := p.write(make([]byte, 20)); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("err %v", err)
	}
	close(release)
	time.Sleep(20 * time.Millisecond)
	if n := len(segs); n != 1 {
		t.Errorf("%d segments written", n)
	}
}

func TestAwaitBeacon(t *testing.T) {
	p, _ := testProxy(t)
	other := bytes.Repeat([]byte{9}, 8)
	p.onNotify(beacon(p.k.networkID, 5))
	if err := p.awaitBeacon(time.Second); err != nil || p.currentIV() != 5 {
		t.Errorf("ours: err %v iv %d", err, p.currentIV())
	}
	p.onNotify(beacon(other, 7)) // a neighbour's, relayed later
	if err := p.awaitBeacon(time.Second); err != nil || p.currentIV() != 5 {
		t.Errorf("neighbour: err %v iv %d", err, p.currentIV())
	}

	p, _ = testProxy(t)
	p.onNotify(beacon(other, 7))
	if err := p.awaitBeacon(time.Second); !errors.Is(err, errOtherMesh) || p.currentIV() != 0 {
		t.Errorf("foreign: err %v iv %d", err, p.currentIV())
	}

	p, _ = testProxy(t)
	p.onNotify(beacon(other, 7))
	p.onNotify(beacon(p.k.networkID, 5)) // on both
	if err := p.awaitBeacon(time.Second); err != nil || p.currentIV() != 5 {
		t.Errorf("both: err %v iv %d", err, p.currentIV())
	}

	p, _ = testProxy(t)
	if err := p.awaitBeacon(time.Millisecond); err != nil {
		t.Errorf("none: err %v", err)
	}
}

// The proxy rejects a filter sent with the wrong IV index, so it is sent again
// before the next message once a beacon has changed the index.
func TestFilterResentOnNewIV(t *testing.T) {
	p, wrote := testProxy(t)
	n := uint32(0)
	if err := p.handshake(0x7F01, 0xC000, func() uint32 { n++; return n }, 1); err != nil {
		t.Fatal(err)
	}
	l := &bleLink{p}
	params := telinkOnOff(true)
	addrs := []byte{0x7F, 0x01, 0xFF, 0xFF, 0xC0, 0x00, 0x00, 0x01}
	filter := func(seq, iv uint32) [][]byte {
		return [][]byte{
			p.k.proxyConfigPDU(seq, 0x7F01, iv, proxyCfgSetFilterType, []byte{proxyFilterWhitelist}),
			p.k.proxyConfigPDU(seq+1, 0x7F01, iv, proxyCfgAddAddresses, addrs),
		}
	}
	access := func(seq, iv uint32) []byte { return p.k.accessPDU(seq, 0x7F01, 2, iv, opTelinkCmd, params) }
	send := func() {
		t.Helper()
		if err := l.send(2, params); err != nil {
			t.Fatal(err)
		}
	}
	send()
	p.onNotify(beacon(p.k.networkID, 0)) // no change
	send()
	p.onNotify(beacon(p.k.networkID, 6))
	send()
	send()

	want := append(filter(1, 0), access(3, 0), access(4, 0))
	want = append(append(want, filter(5, 6)...), access(7, 6), access(8, 6))
	if !reflect.DeepEqual(*wrote, want) {
		t.Errorf("wrote %x\nwant  %x", *wrote, want)
	}
}

func TestLinkCloseOnce(t *testing.T) {
	shorten(t, &dropGrace, time.Millisecond)
	p, _ := testProxy(t)
	calls := 0
	p.disconnect = func() error { calls++; return nil }
	l := &bleLink{p}
	if !l.alive() {
		t.Error("not alive")
	}
	l.close()
	p.release(false)
	if calls != 1 {
		t.Errorf("disconnected %d times", calls)
	}
}
