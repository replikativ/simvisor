# Copyright 2027 The gVisor Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Compare shared mappings after each operation with a byte model and native Linux."""
import ctypes
import mmap
import os
import random
import struct
import sys
import zlib

page = mmap.PAGESIZE
size = page * 513
fd = os.memfd_create("sequence")
os.ftruncate(fd, size)
shared = mmap.mmap(fd, size)
model = bytearray(b"x" * size)
shared[:] = model
private = mmap.mmap(fd, page, access=mmap.ACCESS_COPY)
private[0] = 77
libc = ctypes.CDLL(None, use_errno=True)
libc.mprotect.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]


def protect(pos, perms):
    addr = ctypes.addressof(ctypes.c_char.from_buffer(shared, pos))
    if libc.mprotect(addr, page, perms):
        raise OSError(ctypes.get_errno(), "mprotect")


# Use a pipe in each direction so comparisons only observe completed writes.
requests, send = os.pipe()
replies, reply = os.pipe()
request = struct.Struct("<IB")
pid = os.fork()
if not pid:
    os.close(send)
    os.close(replies)
    reader = mmap.mmap(fd, size, access=mmap.ACCESS_READ)
    while data := os.read(requests, request.size):
        offset, value = request.unpack(data)
        if value:
            shared[offset] = value
            if os.read(requests, 1) != b"!":
                raise RuntimeError("missing writer barrier")
        if private[0] != 77:
            raise RuntimeError("private copy changed")
        os.write(reply, struct.pack("<I", zlib.crc32(reader)))
    os._exit(0)

os.close(requests)
os.close(reply)


def check(step):
    (child,) = struct.unpack("<I", os.read(replies, 4))
    expected = zlib.crc32(model)
    if child != expected or zlib.crc32(shared) != expected or private[0] != 77:
        raise RuntimeError("mapping mismatch", step, child, expected, zlib.crc32(shared))
    return expected


def run(seed):
    os.write(send, request.pack(0, 0))
    digest = check("initial")
    if seed == 0:
        return digest
    # Grow an already faulted alias before any write makes the page local.
    with mmap.mmap(fd, page) as alias:
        if alias[0] != model[0]:
            raise RuntimeError("read before resize")
        alias.resize(size)
        if alias[-1] != model[-1] or alias[0] != model[0]:
            raise RuntimeError("read after resize")
    # Exercise a shared write to the same byte as the private copy.
    shared[0] = model[0] = 1 + seed % 254
    rng = random.Random(seed)
    for i in range(48):
        op = rng.randrange(8)
        pos = rng.choice([1, 31, 32, 511, 512, rng.randrange(1, 513)]) * page
        value = rng.randrange(1, 256)
        # Concurrent writes are to distinct bytes. Compare only after both.
        if op == 0:
            os.write(send, request.pack(pos + 1, value))
            model[pos + 1] = value
            shared[pos] = model[pos] = value
            os.write(send, b"!")
        else:
            if op == 1:
                if os.pwrite(fd, bytes([value]), pos) != 1:
                    raise RuntimeError("short pwrite")
                model[pos] = value
            elif op == 2:
                shared.madvise(mmap.MADV_DONTNEED, pos, page)
            elif op == 3:
                protect(pos, mmap.PROT_READ)
                if shared[pos] != model[pos]:
                    raise RuntimeError("protected read mismatch")
                protect(pos, mmap.PROT_READ | mmap.PROT_WRITE)
                shared[pos] = model[pos] = value
            elif op == 4:
                tail = size - rng.randrange(1, 2 * page)
                os.ftruncate(fd, tail)
                os.ftruncate(fd, size)
                model[tail:] = bytes(size - tail)
            elif op == 5:
                with mmap.mmap(fd, page, offset=pos) as alias:
                    if alias[0] != model[pos]:
                        raise RuntimeError("new alias mismatch")
                    alias[0] = model[pos] = value
            elif op == 6:
                # The source byte must differ from the destination.
                shared[0] = model[0] = (model[pos] + 1) % 256
                if os.preadv(fd, [memoryview(shared)[pos:pos + 1]], 0) != 1:
                    raise RuntimeError("short preadv")
                model[pos] = model[0]
            else:
                # Resize a shared alias to the existing file size (mremap).
                with mmap.mmap(fd, page) as alias:
                    alias.resize(size)
                    alias[pos] = model[pos] = value
            os.write(send, request.pack(0, 0))
        digest = zlib.crc32(struct.pack("<I", check((seed, i, op))), digest)
    if os.pread(fd, size, 0) != model:
        raise RuntimeError("file contents differ", seed)
    return digest


for line in sys.stdin:
    seed = int(line)
    try:
        print(seed, run(seed), zlib.crc32(model), private[0], size, flush=True)
    except Exception as exc:
        print(repr(exc), flush=True)
        raise

os.close(send)
if os.waitpid(pid, 0)[1]:
    raise RuntimeError("reader failed")
