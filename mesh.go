package main

// Bluetooth Mesh (Mesh Profile 1.0 §3.4–3.8, §6) message construction for
// the Telink SIG mesh that Sidus / amaran fixtures run.
//
// Protocol facts (from wesbos/amaran-BLE-control and R44VC0RP/amcli, both
// verified against live fixtures):
//   - Physical output is driven by the Telink vendor opcode 0x26 with a
//     10-byte payload; standard Generic OnOff is decoupled from the LEDs.
//   - Messages are app-key encrypted and injected through any fixture's
//     Mesh Proxy GATT service (0x1828, Data In 0x2ADD, Data Out 0x2ADE).
//   - The proxy only relays once a filter has been configured.

import (
	"crypto/aes"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	opTelinkCmd = 0x26

	proxyTypeNetwork     = 0x00
	proxyTypeBeacon      = 0x01
	proxyTypeProxyConfig = 0x02

	proxyCfgSetFilterType = 0x00
	proxyCfgAddAddresses  = 0x01
	proxyFilterWhitelist  = 0x00

	defaultTTL = 10
)

// ─── AES primitives ─────────────────────────────────────────────────────────

func aesECB(key, block []byte) []byte {
	c, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // keys are always 16 bytes here
	}
	out := make([]byte, 16)
	c.Encrypt(out, block)
	return out
}

// aesCMAC implements RFC 4493.
func aesCMAC(key, msg []byte) []byte {
	c, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	l := make([]byte, 16)
	c.Encrypt(l, l)
	k1 := cmacShift(l)
	k2 := cmacShift(k1)

	n := (len(msg) + 15) / 16
	complete := n > 0 && len(msg)%16 == 0
	if n == 0 {
		n = 1
	}
	last := make([]byte, 16)
	if complete {
		copy(last, msg[(n-1)*16:])
		subtle.XORBytes(last, last, k1)
	} else {
		rem := msg[(n-1)*16:]
		copy(last, rem)
		last[len(rem)] = 0x80
		subtle.XORBytes(last, last, k2)
	}
	x := make([]byte, 16)
	for i := 0; i < n-1; i++ {
		subtle.XORBytes(x, x, msg[i*16:(i+1)*16])
		c.Encrypt(x, x)
	}
	subtle.XORBytes(x, x, last)
	c.Encrypt(x, x)
	return x
}

func cmacShift(in []byte) []byte {
	out := make([]byte, 16)
	var carry byte
	for i := 15; i >= 0; i-- {
		out[i] = in[i]<<1 | carry
		carry = in[i] >> 7
	}
	if in[0]&0x80 != 0 {
		out[15] ^= 0x87
	}
	return out
}

// ccmEncrypt implements AES-CCM (RFC 3610) with a 13-byte nonce (L=2), no
// associated data, and a micLen-byte tag. Returns ciphertext||MIC.
func ccmEncrypt(key, nonce, plaintext []byte, micLen int) []byte {
	if len(nonce) != 13 || len(plaintext) > 0xFFFF {
		panic("ccm: bad nonce or message length")
	}
	c, _ := aes.NewCipher(key)

	// CBC-MAC over B0 || payload blocks.
	b := make([]byte, 16)
	b[0] = byte(((micLen-2)/2)<<3 | 1) // Adata=0, M', L'=1
	copy(b[1:14], nonce)
	binary.BigEndian.PutUint16(b[14:], uint16(len(plaintext)))
	x := make([]byte, 16)
	c.Encrypt(x, b)
	for i := 0; i < len(plaintext); i += 16 {
		blk := make([]byte, 16)
		copy(blk, plaintext[i:])
		subtle.XORBytes(x, x, blk)
		c.Encrypt(x, x)
	}

	// CTR: A_i = flags(L'=1) || nonce || counter(i).
	a := make([]byte, 16)
	a[0] = 1
	copy(a[1:14], nonce)
	s := make([]byte, 16)
	out := make([]byte, len(plaintext)+micLen)
	for i := 0; i < len(plaintext); i += 16 {
		binary.BigEndian.PutUint16(a[14:], uint16(i/16+1))
		c.Encrypt(s, a)
		end := min(i+16, len(plaintext))
		subtle.XORBytes(out[i:end], plaintext[i:end], s)
	}
	binary.BigEndian.PutUint16(a[14:], 0)
	c.Encrypt(s, a)
	subtle.XORBytes(out[len(plaintext):], x[:micLen], s[:micLen])
	return out
}

// ccmDecrypt reverses ccmEncrypt, returning ok=false if the MIC is wrong.
func ccmDecrypt(key, nonce, data []byte, micLen int) ([]byte, bool) {
	n := len(data) - micLen
	if n < 0 {
		return nil, false
	}
	// CTR mode is its own inverse; re-encrypting then checks the MIC.
	plain := ccmEncrypt(key, nonce, data[:n], micLen)[:n]
	want := ccmEncrypt(key, nonce, plain, micLen)[n:]
	if subtle.ConstantTimeCompare(want, data[n:]) != 1 {
		return nil, false
	}
	return plain, true
}

// ─── Key derivation (Mesh Profile §3.8.2) ──────────────────────────────────

func s1(m []byte) []byte { return aesCMAC(make([]byte, 16), m) }

// k2 returns NID, EncryptionKey, PrivacyKey for a NetKey (master credentials).
func k2(netKey []byte) (nid byte, encKey, privKey []byte) {
	t := aesCMAC(s1([]byte("smk2")), netKey)
	t1 := aesCMAC(t, []byte{0x00, 0x01})
	t2 := aesCMAC(t, append(append([]byte{}, t1...), 0x00, 0x02))
	t3 := aesCMAC(t, append(append([]byte{}, t2...), 0x00, 0x03))
	return t1[15] & 0x7F, t2, t3
}

// k3 returns the 8-byte Network ID carried in Secure Network Beacons.
func k3(netKey []byte) []byte {
	t := aesCMAC(s1([]byte("smk3")), netKey)
	return aesCMAC(t, []byte("id64\x01"))[8:16]
}

// k4 returns the 6-bit AID for an AppKey.
func k4(appKey []byte) byte {
	t := aesCMAC(s1([]byte("smk4")), appKey)
	return aesCMAC(t, []byte("id6\x01"))[15] & 0x3F
}

// ─── Mesh network state ────────────────────────────────────────────────────

type meshKeys struct {
	appKey    []byte
	aid       byte
	nid       byte
	encKey    []byte
	privKey   []byte
	networkID []byte
}

func newMeshKeys(netKey, appKey []byte) (*meshKeys, error) {
	if len(netKey) != 16 || len(appKey) != 16 {
		return nil, errors.New("mesh keys must be 16 bytes")
	}
	nid, enc, priv := k2(netKey)
	return &meshKeys{
		appKey: appKey, aid: k4(appKey),
		nid: nid, encKey: enc, privKey: priv,
		networkID: k3(netKey),
	}, nil
}

func be24(v uint32) []byte { return []byte{byte(v >> 16), byte(v >> 8), byte(v)} }
func be16(v uint16) []byte { return []byte{byte(v >> 8), byte(v)} }
func be32(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func appNonce(seq uint32, src, dst uint16, iv uint32) []byte {
	return cat([]byte{0x01, 0x00}, be24(seq), be16(src), be16(dst), be32(iv))
}

func netNonce(ctl, ttl byte, seq uint32, src uint16, iv uint32) []byte {
	return cat([]byte{0x00, ctl<<7 | ttl&0x7F}, be24(seq), be16(src), []byte{0, 0}, be32(iv))
}

func proxyNonce(seq uint32, src uint16, iv uint32) []byte {
	return cat([]byte{0x03, 0x00}, be24(seq), be16(src), []byte{0, 0}, be32(iv))
}

// obfuscateAndWrap finishes a network PDU: obfuscates CTL/TTL/SEQ/SRC with
// the privacy key, prepends IVI|NID and the proxy PDU type byte.
func (k *meshKeys) obfuscateAndWrap(proxyType, ctl, ttl byte, seq uint32, src uint16, iv uint32, encrypted []byte) []byte {
	pecb := aesECB(k.privKey, cat(make([]byte, 5), be32(iv), encrypted[:7]))
	hdr := cat([]byte{ctl<<7 | ttl&0x7F}, be24(seq), be16(src))
	subtle.XORBytes(hdr, hdr, pecb[:6])
	return cat([]byte{proxyType}, []byte{byte(iv&1)<<7 | k.nid&0x7F}, hdr, encrypted)
}

// accessPDU builds a complete proxy PDU carrying an unsegmented access
// message (opcode 0x26 has a 1-byte opcode; 11-byte access PDUs fit).
func (k *meshKeys) accessPDU(seq uint32, src, dst uint16, iv uint32, opcode byte, params []byte) []byte {
	access := cat([]byte{opcode}, params)
	upper := ccmEncrypt(k.appKey, appNonce(seq, src, dst, iv), access, 4)
	lower := cat([]byte{0x40 | k.aid&0x3F}, upper) // SEG=0, AKF=1
	enc := ccmEncrypt(k.encKey, netNonce(0, defaultTTL, seq, src, iv), cat(be16(dst), lower), 4)
	return k.obfuscateAndWrap(proxyTypeNetwork, 0, defaultTTL, seq, src, iv, enc)
}

// proxyConfigPDU builds a Proxy Configuration message (Mesh Profile §6.5).
func (k *meshKeys) proxyConfigPDU(seq uint32, src uint16, iv uint32, opcode byte, params []byte) []byte {
	payload := cat([]byte{0, 0}, []byte{opcode}, params) // DST = unassigned
	enc := ccmEncrypt(k.encKey, proxyNonce(seq, src, iv), payload, 8)
	return k.obfuscateAndWrap(proxyTypeProxyConfig, 1, 0, seq, src, iv, enc)
}

// parseAccessPDU is the inverse of accessPDU. It accepts only unsegmented,
// app-key encrypted access messages on our network. iv is the current IV
// index; a PDU sent under the previous one is recognised by its IVI bit.
func (k *meshKeys) parseAccessPDU(pdu []byte, iv uint32) (src, dst uint16, access []byte, ok bool) {
	// type, IVI|NID, 6 obfuscated header bytes, then at least DST + NetMIC.
	if len(pdu) < 15 || pdu[0]&0x3F != proxyTypeNetwork || pdu[1]&0x7F != k.nid {
		return
	}
	if uint32(pdu[1]>>7) != iv&1 {
		if iv == 0 {
			return
		}
		iv--
	}
	enc := pdu[8:]
	hdr := make([]byte, 6)
	subtle.XORBytes(hdr, pdu[2:8], aesECB(k.privKey, cat(make([]byte, 5), be32(iv), enc[:7]))[:6])
	if hdr[0]&0x80 != 0 { // control message, not access
		return
	}
	seq := uint32(hdr[1])<<16 | uint32(hdr[2])<<8 | uint32(hdr[3])
	from := binary.BigEndian.Uint16(hdr[4:])

	plain, good := ccmDecrypt(k.encKey, netNonce(0, hdr[0]&0x7F, seq, from, iv), enc, 4)
	// DST, then a lower transport byte with SEG=0, AKF=1 and our AID.
	if !good || len(plain) < 3 || plain[2] != 0x40|k.aid {
		return
	}
	to := binary.BigEndian.Uint16(plain)
	access, good = ccmDecrypt(k.appKey, appNonce(seq, from, to, iv), plain[3:], 4)
	if !good {
		return 0, 0, nil, false
	}
	return from, to, access, true
}

// segmentProxyPDU splits a proxy PDU to fit the link's ATT payload using
// Proxy SAR (Mesh Profile §6.3.1). A PDU that fits is returned unchanged.
func segmentProxyPDU(pdu []byte, maxLen int) [][]byte {
	if len(pdu) <= maxLen || maxLen < 2 {
		return [][]byte{pdu}
	}
	typ, body := pdu[0]&0x3F, pdu[1:]
	chunk := maxLen - 1
	var out [][]byte
	for i := 0; i < len(body); i += chunk {
		end := min(i+chunk, len(body))
		sar := byte(0x80) // continuation
		switch {
		case i == 0:
			sar = 0x40 // first
		case end == len(body):
			sar = 0xC0 // last
		}
		out = append(out, cat([]byte{sar | typ}, body[i:end]))
	}
	return out
}

// ─── Telink 0x26 payloads ──────────────────────────────────────────────────

// telinkOnOff returns the 10-byte on/off payload (cmd_type 0x8C); p[0] is
// the checksum of p[1..9].
func telinkOnOff(on bool) []byte {
	p := make([]byte, 10)
	if on {
		p[8] = 0x01
	}
	p[9] = 0x8C
	var sum byte
	for _, b := range p[1:] {
		sum += b
	}
	p[0] = sum
	return p
}

// telinkBrightness returns the 10-byte brightness payload (cmd_type 0x8F).
// level is 0..1000; colour and power are not part of the message.
func telinkBrightness(level int) []byte {
	p := make([]byte, 10)
	p[7] = byte(level&3) << 6
	p[8] = byte(level >> 2)
	p[9] = 0x8F
	var sum byte
	for _, b := range p[1:] {
		sum += b
	}
	p[0] = sum
	return p
}

// telinkStatusRequest asks a fixture for its state (cmd_type 0x0E). The
// reply is addressed to the provisioner (0x0001), not to the sender.
func telinkStatusRequest() []byte {
	p := make([]byte, 10)
	p[0], p[9] = 0x0E, 0x0E
	return p
}

// lightState is a fixture's decoded status reply.
type lightState struct {
	On, HSI   bool
	Intensity int // 0..1000
	Kelvin    int // CCT mode
	GM        int // green/magenta -10..10 (CCT mode)
	Hue, Sat  int // HSI mode

	Unknown bool // the light replied, but not with a state we can read
	Type    byte // cmd type of that reply
}

// decodeTelinkStatus reads a 10-byte status payload (bit layout from
// R44VC0RP/amcli). ok is false for bad checksums and non-state replies.
func decodeTelinkStatus(p []byte) (lightState, bool) {
	if !validChecksum(p) {
		return lightState{}, false
	}
	low := binary.LittleEndian.Uint64(p)
	s := lightState{
		On:        low>>8&1 == 1,
		Intensity: min(int(p[8])<<2|int(p[7])>>6, 1000),
	}
	switch p[9] & 0x7F {
	case 0x02: // CCT
		cct := int(low >> 52 & 0x3FF) // kelvin/10
		if low>>42&1 == 1 {
			cct += 1000
		}
		s.Kelvin = cct * 10
		s.GM = max(-10, min(10, int(low>>45&0x7F)-10))
	case 0x01: // HSI
		s.HSI = true
		s.Sat = min(int(p[6]&0x1F)<<2|int(p[5]>>6), 100)
		s.Hue = min(int(p[7]&0x3F)<<3|int(p[6]>>5), 360)
	default:
		return lightState{}, false
	}
	return s, true
}

// recordReply stores one fixture's status payload. An intact reply of a type we
// can't read is noted, but never replaces a state; corrupt ones are ignored.
func recordReply(states map[uint16]lightState, src uint16, p []byte) {
	if s, ok := decodeTelinkStatus(p); ok {
		states[src] = s
		return
	}
	if _, seen := states[src]; seen || !validChecksum(p) {
		return
	}
	states[src] = lightState{Unknown: true, Type: p[9] & 0x7F}
}

// answered counts the lights whose state we actually know.
func answered(states map[uint16]lightState) (n int) {
	for _, s := range states {
		if !s.Unknown {
			n++
		}
	}
	return n
}

func validChecksum(p []byte) bool {
	if len(p) != 10 {
		return false
	}
	var sum byte
	for _, b := range p[1:] {
		sum += b
	}
	return sum == p[0]
}

func (s lightState) String() string {
	switch {
	case s.Unknown:
		return fmt.Sprintf("unrecognised reply (type %#02x)", s.Type)
	case !s.On:
		return "off"
	case s.HSI:
		return fmt.Sprintf("on, %g%%, hue %d, sat %d", float64(s.Intensity)/10, s.Hue, s.Sat)
	}
	out := fmt.Sprintf("on, %g%%, %dK", float64(s.Intensity)/10, s.Kelvin)
	if s.GM != 0 {
		out += fmt.Sprintf(", gm%+d", s.GM)
	}
	return out
}

// ─── Inbound: Secure Network Beacon ────────────────────────────────────────

// parseSecureBeacon returns the Network ID and IV index carried by a proxy
// beacon PDU (already reassembled), or ok=false.
func parseSecureBeacon(pdu []byte) (networkID []byte, iv uint32, ok bool) {
	if len(pdu) < 23 || pdu[0]&0x3F != proxyTypeBeacon || pdu[1] != 0x01 {
		return nil, 0, false
	}
	return pdu[3:11], binary.BigEndian.Uint32(pdu[11:15]), true
}

// sarReassembler rebuilds proxy PDUs that arrive split across notifications.
type sarReassembler struct{ buf []byte }

func (r *sarReassembler) feed(seg []byte) []byte {
	if len(seg) == 0 {
		return nil
	}
	switch seg[0] & 0xC0 {
	case 0x00:
		r.buf = nil
		return seg
	case 0x40:
		r.buf = []byte{seg[0] & 0x3F}
		r.buf = append(r.buf, seg[1:]...)
	case 0x80:
		if r.buf != nil {
			r.buf = append(r.buf, seg[1:]...)
		}
	case 0xC0:
		if r.buf != nil {
			out := append(r.buf, seg[1:]...)
			r.buf = nil
			return out
		}
	}
	return nil
}
