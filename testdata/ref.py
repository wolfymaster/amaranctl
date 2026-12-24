"""Independent reference for Mesh PDU construction, using the `cryptography`
library's AES-CMAC / AES-CCM, to cross-check the Go implementation."""
import struct
from cryptography.hazmat.primitives.cmac import CMAC
from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes
from cryptography.hazmat.primitives.ciphers.aead import AESCCM


def cmac(k, m):
    c = CMAC(algorithms.AES(k)); c.update(m); return c.finalize()


def ecb(k, b):
    e = Cipher(algorithms.AES(k), modes.ECB()).encryptor(); return e.update(b) + e.finalize()


def s1(m): return cmac(bytes(16), m)


def k2(n):
    t = cmac(s1(b"smk2"), n)
    t1 = cmac(t, b"\x00\x01"); t2 = cmac(t, t1 + b"\x00\x02"); t3 = cmac(t, t2 + b"\x00\x03")
    return t1[15] & 0x7F, t2, t3


def k3(n): return cmac(cmac(s1(b"smk3"), n), b"id64\x01")[8:]
def k4(a): return cmac(cmac(s1(b"smk4"), a), b"id6\x01")[15] & 0x3F


NET = bytes.fromhex("0D8094267D3F4EA5B06B324C8C0AD926")
APP = bytes.fromhex("AB1C91DC421149FF87694B05A236F214")
NID, ENC, PRIV = k2(NET); AID = k4(APP)


def wrap(ptype, ctl, ttl, seq, src, iv, enc):
    pecb = ecb(PRIV, bytes(5) + struct.pack(">I", iv) + enc[:7])
    hdr = bytes([ctl << 7 | ttl]) + seq.to_bytes(3, "big") + src.to_bytes(2, "big")
    return bytes([ptype, (iv & 1) << 7 | NID]) + bytes(a ^ b for a, b in zip(hdr, pecb)) + enc


def onoff(on):
    p = bytearray(10); p[8] = 1 if on else 0; p[9] = 0x8C; p[0] = sum(p[1:]) & 0xFF; return bytes(p)


def access(seq, src, dst, iv, params):
    an = b"\x01\x00" + seq.to_bytes(3, "big") + src.to_bytes(2, "big") + dst.to_bytes(2, "big") + struct.pack(">I", iv)
    upper = AESCCM(APP, 4).encrypt(an, b"\x26" + params, None)
    nn = bytes([0, 10]) + seq.to_bytes(3, "big") + src.to_bytes(2, "big") + b"\0\0" + struct.pack(">I", iv)
    enc = AESCCM(ENC, 4).encrypt(nn, dst.to_bytes(2, "big") + bytes([0x40 | AID]) + upper, None)
    return wrap(0, 0, 10, seq, src, iv, enc)


def proxycfg(seq, src, iv, op, params):
    pn = b"\x03\x00" + seq.to_bytes(3, "big") + src.to_bytes(2, "big") + b"\0\0" + struct.pack(">I", iv)
    enc = AESCCM(ENC, 8).encrypt(pn, b"\0\0" + bytes([op]) + params, None)
    return wrap(2, 1, 0, seq, src, iv, enc)


print("nid", hex(NID), "enc", ENC.hex(), "priv", PRIV.hex(), "aid", hex(AID), "netid", k3(NET).hex())
print(access(1234567, 0x7F01, 0xC000, 0x12345, onoff(True)).hex())
print(access(1000001, 0x0001, 10, 0, onoff(False)).hex())
print(proxycfg(77, 0x7F01, 0, 0x00, b"\x00").hex())
print(proxycfg(78, 0x7F01, 0, 0x01, bytes.fromhex("7f01ffffc000")).hex())
