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

# Exercise the shared-memory restore path through branch-memory.clj.
import mmap
import os
import sys
import zlib

size = int(os.environ["MB"]) << 20
fd = os.memfd_create("branches")
os.ftruncate(fd, size)
writer = mmap.mmap(fd, size)
reader = mmap.mmap(fd, size, access=mmap.ACCESS_READ)
for pos in range(0, size, 4096):
    writer[pos] = 17

writer[-1] = 29
requests, send = os.pipe()
replies, reply = os.pipe()
pid = os.fork()
if not pid:
    os.close(send)
    os.close(replies)
    while os.read(requests, 1):
        os.write(reply, zlib.crc32(reader).to_bytes(4, "little"))
    os._exit(0)

os.close(requests)
os.close(reply)
for line in sys.stdin:
    op, *args = line.split()
    if op == "change":
        seed = int(args[0])
        # Exercise write batching in both directions and leave most pages
        # unchanged for an incremental checkpoint.
        pages = range(4096, size // 8, 4096)
        for pos in pages if seed % 2 else reversed(pages):
            writer[pos] = seed
        # Truncation must clear the retained partial page even if a
        # reader still maps that page directly from the checkpoint.
        if reader[-1] != 29:
            raise RuntimeError("unexpected initial tail")
        os.ftruncate(fd, size - 1)
        os.ftruncate(fd, size)
        if writer[-1] or reader[-1]:
            raise RuntimeError("stale truncated byte")
        # Write to a different window, still mapped by the other reader.
        if os.pwrite(fd, bytes([seed]), size // 2) != 1:
            raise RuntimeError("short write")
        if writer[4096] != seed or reader[size // 2] != seed:
            raise RuntimeError("lost write")
    os.write(send, b"?")
    child = int.from_bytes(os.read(replies, 4), "little")
    checks = (zlib.crc32(writer), zlib.crc32(reader), child)
    if len(set(checks)) != 1:
        raise RuntimeError("shared mappings disagree", checks)
    print(*checks, writer[4096], reader[size // 2], flush=True)

os.close(send)
if os.waitpid(pid, 0)[1]:
    raise RuntimeError("reader failed")
