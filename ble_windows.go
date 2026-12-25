//go:build windows

package main

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tinygo.org/x/bluetooth"
)

var (
	uuidProxyService = bluetooth.New16BitUUID(0x1828)
	uuidProxyDataIn  = bluetooth.New16BitUUID(0x2ADD)
	uuidProxyDataOut = bluetooth.New16BitUUID(0x2ADE)
)

const telinkCompanyID = 0x0211

// linkDown is set when Windows reports the current fixture disconnected.
// tinygo's WinRT backend closes and releases the device itself at that point,
// so after a drop the Device must not be used (or Disconnect()ed) again.
var linkDown atomic.Bool

// dialled is the address last connected to. A late disconnect event from an
// earlier device must not mark the current link as down.
var dialled atomic.Value // string

func watchLink(adapter *bluetooth.Adapter) {
	adapter.SetConnectHandler(func(dev bluetooth.Device, connected bool) {
		if addr, _ := dialled.Load().(string); !connected && dev.Address.String() == addr {
			linkDown.Store(true)
			debugf("<- link status: disconnected")
		}
	})
}

// closeLink disconnects unless Windows already tore the link down.
func closeLink(dev bluetooth.Device) {
	if !linkDown.Load() {
		_ = dev.Disconnect()
	}
}

type candidate struct {
	addr bluetooth.Address
	name string
	rssi int16
	ours bool // MAC matches a fixture from amaran.db
}

// advMAC pulls the fixture MAC Telink embeds in manufacturer data.
func advMAC(r bluetooth.ScanResult) string {
	for _, m := range r.ManufacturerData() {
		if m.CompanyID == telinkCompanyID && len(m.Data) >= 7 {
			var parts []string
			for _, b := range m.Data[1:7] {
				parts = append(parts, fmt.Sprintf("%02X", b))
			}
			return strings.Join(parts, ":")
		}
	}
	return ""
}

func scanProxies(adapter *bluetooth.Adapter, ourMACs map[string]bool, timeout time.Duration) ([]candidate, error) {
	var mu sync.Mutex
	found := map[string]*candidate{}
	gotOurs := make(chan struct{}, 1)

	go func() {
		select {
		case <-gotOurs:
			time.Sleep(300 * time.Millisecond) // brief grace for a stronger signal
		case <-time.After(timeout):
		}
		_ = adapter.StopScan()
	}()

	err := adapter.Scan(func(_ *bluetooth.Adapter, r bluetooth.ScanResult) {
		addr := strings.ToUpper(r.Address.String())
		mac := advMAC(r)
		ours := ourMACs[addr] || (mac != "" && ourMACs[mac])
		if !ours && !r.HasServiceUUID(uuidProxyService) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		c, seen := found[addr]
		if !seen {
			c = &candidate{addr: r.Address}
			found[addr] = c
			debugf("found %s %q rssi=%d ours=%v", addr, r.LocalName(), r.RSSI, ours)
		}
		c.rssi = r.RSSI
		if n := r.LocalName(); n != "" {
			c.name = n
		}
		if ours && !c.ours {
			c.ours = true
			select {
			case gotOurs <- struct{}{}:
			default:
			}
		}
	})
	if err != nil {
		return nil, fmt.Errorf("bluetooth scan: %w", err)
	}

	var out []candidate
	for _, c := range found {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ours != out[j].ours {
			return out[i].ours
		}
		return out[i].rssi > out[j].rssi
	})
	return out, nil
}

type proxyLink struct {
	dev    bluetooth.Device
	dataIn bluetooth.DeviceCharacteristic
	maxLen int
	k      *meshKeys

	mu         sync.Mutex
	sar        sarReassembler
	beaconNet  []byte
	ivIndex    uint32
	beaconSeen chan struct{}
	cfgStatus  chan struct{}
	inbound    chan meshReply // access messages relayed to us by the proxy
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
		if nid, iv, ok := parseSecureBeacon(pdu); ok {
			p.beaconNet, p.ivIndex = append([]byte{}, nid...), iv
			debugf("<- secure network beacon, IV index %#x", iv)
			signal(p.beaconSeen)
		}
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

func (p *proxyLink) write(pdu []byte) error {
	if linkDown.Load() {
		return errLinkDropped
	}
	for _, seg := range segmentProxyPDU(pdu, p.maxLen) {
		if _, err := p.dataIn.WriteWithoutResponse(seg); err != nil {
			return err
		}
	}
	return nil
}

func withTimeout[T any](d time.Duration, fn func() (T, error)) (T, error) {
	type res struct {
		v   T
		err error
	}
	ch := make(chan res, 1)
	go func() { v, err := fn(); ch <- res{v, err} }()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-time.After(d):
		var zero T
		return zero, fmt.Errorf("timed out after %s", d)
	}
}

func openProxy(adapter *bluetooth.Adapter, c candidate, k *meshKeys) (*proxyLink, error) {
	dialled.Store(c.addr.String())
	linkDown.Store(false)
	dev, err := withTimeout(15*time.Second, func() (bluetooth.Device, error) {
		return adapter.Connect(c.addr, bluetooth.ConnectionParams{ConnectionTimeout: bluetooth.NewDuration(10 * time.Second)})
	})
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	p := &proxyLink{dev: dev, k: k, beaconSeen: make(chan struct{}, 1), cfgStatus: make(chan struct{}, 1), inbound: make(chan meshReply, 64)}

	fail := func(err error) (*proxyLink, error) { closeLink(dev); return nil, err }

	svc, err := discoverProxyService(dev)
	if err != nil {
		return fail(err)
	}
	if linkDown.Load() {
		return fail(errLinkDropped)
	}
	chars, err := svc.DiscoverCharacteristics([]bluetooth.UUID{uuidProxyDataIn, uuidProxyDataOut})
	if err != nil {
		return fail(fmt.Errorf("discover characteristics: %w", err))
	}
	var dataOut *bluetooth.DeviceCharacteristic
	for i := range chars {
		switch chars[i].UUID() {
		case uuidProxyDataIn:
			p.dataIn = chars[i]
		case uuidProxyDataOut:
			dataOut = &chars[i]
		}
	}
	if dataOut == nil || p.dataIn.UUID() != uuidProxyDataIn {
		return fail(errors.New("mesh proxy characteristics missing"))
	}

	if linkDown.Load() {
		return fail(errLinkDropped)
	}
	p.maxLen = 20 // default ATT MTU 23 minus 3
	if mtu, err := p.dataIn.GetMTU(); err == nil && mtu > 23 {
		p.maxLen = int(mtu) - 3
	}
	debugf("ATT payload limit %d bytes", p.maxLen)

	if linkDown.Load() {
		return fail(errLinkDropped)
	}
	if err := dataOut.EnableNotifications(p.onNotify); err != nil {
		return fail(fmt.Errorf("enable notifications: %w", err))
	}

	// The proxy sends a Secure Network Beacon right after subscription; it
	// carries the IV index and identifies which mesh this fixture is on.
	select {
	case <-p.beaconSeen:
	case <-time.After(2 * time.Second):
		debugf("no beacon received, assuming IV index 0")
	}
	p.mu.Lock()
	foreign := p.beaconNet != nil && !bytes.Equal(p.beaconNet, k.networkID)
	p.mu.Unlock()
	if foreign {
		return fail(errors.New("fixture belongs to a different mesh network"))
	}
	return p, nil
}

// discoverProxyService finds the Mesh Proxy service. WinRT creates the GATT
// session before the link is fully up, and an uncached service query issued
// too early can "succeed" with a partial list (seen on a second run right
// after a previous connection). So: let the link settle, then retry, and on
// failure report what Windows did return.
func discoverProxyService(dev bluetooth.Device) (bluetooth.DeviceService, error) {
	const attempts = 6
	var seen []string
	var lastErr error
	time.Sleep(400 * time.Millisecond)
	for i := 1; i <= attempts; i++ {
		if linkDown.Load() {
			return bluetooth.DeviceService{}, errLinkDropped
		}
		all, err := withTimeout(10*time.Second, func() ([]bluetooth.DeviceService, error) {
			return dev.DiscoverServices(nil)
		})
		if err == nil {
			seen = seen[:0]
			for _, s := range all {
				if s.UUID() == uuidProxyService {
					debugf("mesh proxy service found (attempt %d)", i)
					return s, nil
				}
				seen = append(seen, s.UUID().String())
			}
			lastErr = nil
		} else {
			lastErr = err
		}
		if linkDown.Load() {
			return bluetooth.DeviceService{}, errLinkDropped
		}
		debugf("attempt %d/%d: proxy service not listed (got %v, err %v)", i, attempts, seen, err)
		time.Sleep(time.Duration(i) * 500 * time.Millisecond)
	}
	if lastErr != nil {
		return bluetooth.DeviceService{}, fmt.Errorf("service discovery failed: %w", lastErr)
	}
	return bluetooth.DeviceService{}, fmt.Errorf("fixture didn't expose the mesh proxy service (Windows listed %d services: %s)",
		len(seen), strings.Join(seen, ", "))
}

// handshake configures the proxy filter so the fixture relays our PDUs:
// Set Filter Type (whitelist) then Add Addresses. Mirrors the Telink SDK.
func (p *proxyLink) handshake(k *meshKeys, src uint16, group uint16, seq func() uint32, extra ...uint16) error {
	time.Sleep(500 * time.Millisecond)
	debugf("-> proxy: set filter type = whitelist")
	if err := p.write(k.proxyConfigPDU(seq(), src, p.ivIndex, proxyCfgSetFilterType, []byte{proxyFilterWhitelist})); err != nil {
		return err
	}
	select { // amaran firmware never answers; Aputure firmware may.
	case <-p.cfgStatus:
	case <-time.After(1500 * time.Millisecond):
	}
	addrs := cat(be16(src), be16(0xFFFF), be16(group))
	for _, a := range extra {
		addrs = append(addrs, be16(a)...)
	}
	debugf("-> proxy: add addresses")
	if err := p.write(k.proxyConfigPDU(seq(), src, p.ivIndex, proxyCfgAddAddresses, addrs)); err != nil {
		return err
	}
	time.Sleep(300 * time.Millisecond)
	return nil
}

// withProxy reserves sequence numbers, connects through the nearest proxy
// fixture and runs fn, retrying on other connections until fn succeeds. fn may
// therefore run more than once. block is how many sequence numbers to reserve
// at a time.
func withProxy(c *config, saveSeq func(uint32) error, block uint32, scanTimeout time.Duration,
	fn func(p *proxyLink, k *meshKeys, seq func() uint32) error) error {
	k, err := c.keys()
	if err != nil {
		return err
	}

	seq, err := reserveSeq(c.Seq, block, saveSeq) // retries extend the block
	if err != nil {
		return err
	}

	adapter := bluetooth.DefaultAdapter
	if err := adapter.Enable(); err != nil {
		return fmt.Errorf("enable bluetooth: %w", err)
	}
	watchLink(adapter)

	ours := map[string]bool{}
	for _, l := range c.Lights {
		ours[strings.ToUpper(l.MAC)] = true
	}
	cands, err := scanProxies(adapter, ours, scanTimeout)
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		return errors.New("no mesh lights found nearby; is the light powered and Bluetooth on?")
	}

	var errs []string
	for _, cand := range cands {
		const conns = 3
		for try := 1; try <= conns; try++ {
			debugf("trying %s %q (connection %d/%d)", cand.addr.String(), cand.name, try, conns)
			p, err := openProxy(adapter, cand, k)
			if err == nil {
				err = fn(p, k, seq)
				closeLink(p.dev)
				if err == nil {
					return nil
				}
			}
			debugf("  %v", err)
			errs = append(errs, fmt.Sprintf("%s (connection %d): %v", cand.addr.String(), try, err))
			if strings.Contains(err.Error(), "different mesh") {
				break // not ours; no point retrying
			}
			time.Sleep(time.Duration(try) * time.Second) // let Windows tear the old link down
		}
	}
	return fmt.Errorf("could not reach the mesh:\n  %s", strings.Join(errs, "\n  "))
}

// sendCommands sends each command to its destination over one connection.
func sendCommands(c *config, saveSeq func(uint32) error, cmds []command, scanTimeout time.Duration) error {
	block := uint32(2 + sendRepeats*len(cmds))
	return withProxy(c, saveSeq, block, scanTimeout, func(p *proxyLink, k *meshKeys, seq func() uint32) error {
		if err := p.handshake(k, c.Src, c.GroupAll, seq); err != nil {
			return err
		}
		return sendOn(&bleLink{p, k, c.Src, seq}, cmds)
	})
}

// Fixtures address status replies here (the app's provisioner address),
// whoever asked, so the proxy filter has to let it through.
const provisionerAddr = 0x0001

// queryStatus asks each light (unicast address) for its state. A light that
// doesn't answer is absent from the result.
func queryStatus(c *config, saveSeq func(uint32) error, addrs []uint16, scanTimeout time.Duration) (map[uint16]lightState, error) {
	states := map[uint16]lightState{} // accumulates across connection retries
	block := uint32(2 + queryRounds*len(addrs))
	err := withProxy(c, saveSeq, block, scanTimeout, func(p *proxyLink, k *meshKeys, seq func() uint32) error {
		if err := p.handshake(k, c.Src, c.GroupAll, seq, provisionerAddr); err != nil {
			return err
		}
		var unread []uint16
		for _, a := range addrs {
			if s, ok := states[a]; !ok || s.Unknown {
				unread = append(unread, a)
			}
		}
		got, err := queryOn(&bleLink{p, k, c.Src, seq}, unread)
		for a, s := range got {
			states[a] = s
		}
		return err
	})
	return states, err
}

// newDialer sets up Bluetooth once and returns a dialFunc that connects
// through the nearest proxy fixture that works.
func newDialer(c *config, save func(uint32) error, scanTimeout time.Duration) (dialFunc, error) {
	k, err := c.keys()
	if err != nil {
		return nil, err
	}
	seq, err := reserveSeq(c.Seq, seqBlock, save)
	if err != nil {
		return nil, err
	}
	adapter := bluetooth.DefaultAdapter
	if err := adapter.Enable(); err != nil {
		return nil, fmt.Errorf("enable bluetooth: %w", err)
	}
	watchLink(adapter)
	ours := map[string]bool{}
	for _, l := range c.Lights {
		ours[strings.ToUpper(l.MAC)] = true
	}

	return func() (link, error) {
		cands, err := scanProxies(adapter, ours, scanTimeout)
		if err != nil {
			return nil, err
		}
		if len(cands) == 0 {
			return nil, errors.New("no mesh lights found nearby; is the light powered and Bluetooth on?")
		}
		var errs []string
		for _, cand := range cands {
			debugf("trying %s %q", cand.addr.String(), cand.name)
			p, err := openProxy(adapter, cand, k)
			if err == nil {
				// Status replies go to provisionerAddr; see queryStatus.
				if err = p.handshake(k, c.Src, c.GroupAll, seq, provisionerAddr); err == nil {
					return &bleLink{p, k, c.Src, seq}, nil
				}
				closeLink(p.dev)
			}
			debugf("  %v", err)
			errs = append(errs, fmt.Sprintf("%s: %v", cand.addr.String(), err))
		}
		return nil, fmt.Errorf("could not reach the mesh: %s", strings.Join(errs, "; "))
	}, nil
}

// bleLink is a link through a connected proxy fixture.
type bleLink struct {
	p   *proxyLink
	k   *meshKeys
	src uint16
	seq func() uint32
}

func (l *bleLink) send(dst uint16, params []byte) error {
	l.p.mu.Lock()
	iv := l.p.ivIndex
	l.p.mu.Unlock()
	return l.p.write(l.k.accessPDU(l.seq(), l.src, dst, iv, opTelinkCmd, params))
}

func (l *bleLink) inbox() <-chan meshReply { return l.p.inbound }

func (l *bleLink) alive() bool { return !linkDown.Load() }

func (l *bleLink) close() { closeLink(l.p.dev) }

var _ link = (*bleLink)(nil)

func scanAndPrint(c *config, timeout time.Duration) error {
	adapter := bluetooth.DefaultAdapter
	if err := adapter.Enable(); err != nil {
		return fmt.Errorf("enable bluetooth: %w", err)
	}
	ours := map[string]bool{}
	if c != nil {
		for _, l := range c.Lights {
			ours[strings.ToUpper(l.MAC)] = true
		}
	}
	cands, err := scanProxies(adapter, ours, timeout)
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		fmt.Println("no mesh proxy devices found")
		return nil
	}
	for _, c := range cands {
		tag := ""
		if c.ours {
			tag = "  (yours)"
		}
		fmt.Printf("%s  %4d dBm  %s%s\n", c.addr.String(), c.rssi, c.name, tag)
	}
	return nil
}
