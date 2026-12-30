"""Writes seal_vector.json: one sealed file, made with Python's "cryptography"
and not with the program's own code. Run it in this folder."""
import base64
import json

from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.kdf.hkdf import HKDF

MAGIC = bytes([0x9F, 0x4F, 0x43, 0x01, 0x0D, 0x0A, 0x1A, 0x00])
key = bytes(range(32))
salt = bytes(range(100, 132))
kind = "pack"
cache = "0123456789abcdef0123456789abcdef"
agent = "fedcba9876543210fedcba9876543210"
name = "p-00112233445566778899aabbccddeeff"
plain = b"some contents of a file\x00\xff\n" * 3

context = b"\x00".join([b"optio-save-cache 1", kind.encode(), cache.encode(), agent.encode(), name.encode()])
file_key = HKDF(algorithm=hashes.SHA256(), length=32, salt=salt, info=context).derive(key)
sealed = MAGIC + salt + AESGCM(file_key).encrypt(bytes(12), plain, MAGIC + salt)

b64 = lambda b: base64.b64encode(b).decode()
with open("seal_vector.json", "w") as f:
    json.dump({"key": b64(key), "kind": kind, "cache": cache, "agent": agent, "name": name,
               "plain": b64(plain), "sealed": b64(sealed)}, f, indent=2)
    f.write("\n")
