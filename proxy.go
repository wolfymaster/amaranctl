package main

import (
	"bytes"
	"sync"
	"sync/atomic"
	"time"
)

// writeWait bounds sending one PDU.
var writeWait = 5 * time.Second

// proxyLink is a connection to a fixture's Mesh Proxy service. The Bluetooth
// calls are behind writeSeg and disconnect.
type proxyLink struct {
	conn       *connState
	disconnect func() error
	writeSeg   func([]byte) error
	maxLen     int
	k          *meshKeys

	// What handshake set the proxy filter up with. Only the goroutine using
	// the link touches these.
	src         uint16
	seq         func() uint32
	filterAddrs []byte
	filterIV    uint32

	mu         sync.Mutex
	sar        sarReassembler
	ivIndex    uint32
	onOurMesh  bool // our mesh's beacon has been seen
	foreign    bool // another mesh's beacon has been seen
	beaconSeen chan struct{}
	cfgStatus  chan struct{}
	inbound    chan meshReply // access messages relayed to us by the proxy
}

func newProxyLink(conn *connState, k *meshKeys, disconnect func() error) *proxyLink {
	return &proxyLink{
		conn:       conn,
		disconnect: disconnect,
		maxLen:     20, // default ATT MTU 23 minus 3
		k:          k,
		beaconSeen: make(chan struct{}, 1),
		cfgStatus:  make(chan struct{}, 1),
		inbound:    make(chan meshReply, 64),
	}
}

func (p *proxyLink) onNotify(buf []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pdu := p.sar.feed(append([]byte{}, buf...))
	if pdu == nil {
		return
	}
	switch pdu[0] & 0x3F {
	case proxyTypeNetwork:
		src, dst, access, ok := p.k.parseAccessPDU(pdu, p.ivIndex)
		if !ok {
			debugf("<- ignored, not a readable access message: %x", pdu)
			return
		}
		debugf("<- src=%#04x dst=%#04x access %x", src, dst, access)
		select {
		case p.inbound <- meshReply{src, access}:
		default: // nobody is collecting replies, or we're flooded
		}
	case proxyTypeBeacon:
		nid, iv, ok := parseSecureBeacon(pdu)
		if !ok {
			return
		}
		if bytes.Equal(nid, p.k.networkID) {
			p.onOurMesh, p.ivIndex = true, iv
			debugf("<- secure network beacon, IV index %#x", iv)
		} else {
			p.foreign = true
			debugf("<- secure network beacon of another mesh")
		}
		signal(p.beaconSeen)
	case proxyTypeProxyConfig:
		signal(p.cfgStatus)
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (p *proxyLink) currentIV() uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ivIndex
}

// awaitBeacon waits for the Secure Network Beacon that a proxy sends right
// after subscription. It carries the IV index and identifies the mesh.
func (p *proxyLink) awaitBeacon(wait time.Duration) error {
	select {
	case <-p.beaconSeen:
	case <-time.After(wait):
		debugf("no beacon received, assuming IV index 0")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.foreign && !p.onOurMesh {
		return errOtherMesh
	}
	return nil
}

// write sends one PDU. After an error the link must be given up: a write that
// timed out may still be under way.
func (p *proxyLink) write(pdu []byte) error {
	var abandoned atomic.Bool
	defer abandoned.Store(true)
	return bounded(writeWait, func() error {
		for _, seg := range segmentProxyPDU(pdu, p.maxLen) {
			if abandoned.Load() || p.conn.isDown() {
				return errLinkDropped
			}
			if err := p.writeSeg(seg); err != nil {
				return err
			}
		}
		return nil
	})
}

// handshake configures the proxy filter so the fixture relays our PDUs.
func (p *proxyLink) handshake(src uint16, group uint16, seq func() uint32, extra ...uint16) error {
	p.src, p.seq = src, seq
	p.filterAddrs = cat(be16(src), be16(0xFFFF), be16(group))
	for _, a := range extra {
		p.filterAddrs = append(p.filterAddrs, be16(a)...)
	}
	time.Sleep(500 * time.Millisecond)
	return p.setFilter()
}

// setFilter sends Set Filter Type (whitelist) then Add Addresses. Mirrors the
// Telink SDK.
func (p *proxyLink) setFilter() error {
	iv := p.currentIV()
	debugf("-> proxy: set filter type = whitelist")
	if err := p.write(p.k.proxyConfigPDU(p.seq(), p.src, iv, proxyCfgSetFilterType, []byte{proxyFilterWhitelist})); err != nil {
		return err
	}
	select { // amaran firmware never answers; Aputure firmware may.
	case <-p.cfgStatus:
	case <-time.After(1500 * time.Millisecond):
	}
	debugf("-> proxy: add addresses")
	if err := p.write(p.k.proxyConfigPDU(p.seq(), p.src, iv, proxyCfgAddAddresses, p.filterAddrs)); err != nil {
		return err
	}
	time.Sleep(300 * time.Millisecond)
	p.filterIV = iv
	return nil
}

// release disconnects, once. See connState.release.
func (p *proxyLink) release(mayBeDropping bool) {
	p.conn.release(mayBeDropping, p.disconnect)
}

// bleLink is a link through a connected proxy fixture whose handshake is done.
type bleLink struct{ p *proxyLink }

func (l *bleLink) send(dst uint16, params []byte) error {
	p := l.p
	// The proxy ignores a filter sent with the wrong IV index, which happens
	// if the beacon came late or the index has moved on since.
	if p.currentIV() != p.filterIV {
		debugf("IV index changed, setting the proxy filter again")
		if err := p.setFilter(); err != nil {
			return err
		}
	}
	return p.write(p.k.accessPDU(p.seq(), p.src, dst, p.currentIV(), opTelinkCmd, params))
}

func (l *bleLink) inbox() <-chan meshReply { return l.p.inbound }

func (l *bleLink) alive() bool { return !l.p.conn.isDown() }

// close is mostly called because the link misbehaved, so it always allows for
// a drop in progress.
func (l *bleLink) close() { l.p.release(true) }

var _ link = (*bleLink)(nil)
