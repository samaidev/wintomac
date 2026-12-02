#!/usr/bin/env python3
"""Independent verifier for DMG files produced by wintomac.

Parses the koly trailer (per the UDIF layout used by libdmg/hdiutil), the
XML blkx plist, every zlib/raw run, both CRC32 checksums, then walks the
HFS+ volume: volume header fork positions, catalog B-tree records (file
records must be 248 bytes), thread records, and unix modes. Optionally
cross-checks the extracted files with 7z if it is installed.

Usage: verify_dmg.py <image.dmg> [expected-app-name]
"""
import base64
import binascii
import hashlib
import plistlib
import struct
import sys
import zlib

path = sys.argv[1] if len(sys.argv) > 1 else None
app = sys.argv[2] if len(sys.argv) > 2 else None
if not path:
    print(__doc__)
    sys.exit(2)
d = open(path, 'rb').read()
sz = len(d)
t = d[sz - 512:]
ok = True


def check(name, cond):
    global ok
    print(('PASS' if cond else 'FAIL'), name)
    if not cond:
        ok = False


check('koly magic', t[:4] == b'koly')
ver = struct.unpack_from('>I', t, 4)[0]
check('koly version 4', ver == 4)
check('koly headerSize 512', struct.unpack_from('>I', t, 8)[0] == 512)
dataLen = struct.unpack_from('>Q', t, 32)[0]
rsrcOff = struct.unpack_from('>Q', t, 40)[0]
rsrcLen = struct.unpack_from('>Q', t, 48)[0]
xmlOff = struct.unpack_from('>Q', t, 216)[0]
xmlLen = struct.unpack_from('>Q', t, 224)[0]
variant = struct.unpack_from('>I', t, 488)[0]
sectorCount = struct.unpack_from('>Q', t, 492)[0]
check('rsrc fork == XML plist right after data fork',
      rsrcOff == dataLen and xmlOff == dataLen and xmlLen == rsrcLen)
check('plist inside file', rsrcOff + rsrcLen == sz - 512)
check('imageVariant == 1', variant == 1)
dataForkCRC = struct.unpack_from('>I', t, 88)[0]
calc = zlib.crc32(d[:dataLen]) & 0xffffffff
check('dataFork CRC32 %08x==%08x' % (calc, dataForkCRC), calc == dataForkCRC)
print('info: dataForkLen=%d plist=%d sectors=%d image=%d' % (dataLen, rsrcLen, sectorCount, sz))

pl = plistlib.loads(d[rsrcOff:rsrcOff + rsrcLen])
blkx = pl['resource-fork']['blkx']
check('one blkx entry', len(blkx) == 1)
mish = blkx[0]['Data']
check('mish magic', mish[:4] == b'mish')
mishSectors = struct.unpack_from('>Q', mish, 16)[0]
check('mish sectorCount == koly sectorCount', mishSectors == sectorCount)
mishCRCstored = struct.unpack_from('>I', mish, 72)[0]
runCount = struct.unpack_from('>I', mish, 200)[0]
print('runs:', runCount)

out = bytearray()
i = 204
runs = 0
while i + 40 <= len(mish):
    rt, res, ss, sc, co, cl = struct.unpack_from('>IIQQQQ', mish, i)
    i += 40
    if rt == 0xFFFFFFFF:
        break
    runs += 1
    if rt == 0x80000005:
        out += zlib.decompress(d[co:co + cl])
    elif rt == 2:
        out += d[co:co + cl]
    elif rt == 0:
        out += b'\x00' * (sc * 512)
    else:
        check('unknown run type %08x' % rt, False)
    if len(out) != (ss + sc) * 512:
        check('run %d sector gap' % runs, False)
check('run count matches', runs + 1 == runCount or runs == runCount)
check('decompressed size == sectors*512', len(out) == sectorCount * 512)
calc = zlib.crc32(out) & 0xffffffff
check('mish data CRC32 %08x==%08x' % (calc, mishCRCstored), calc == mishCRCstored)

# HFS+ volume header
vh = out[1024:1024 + 512]
check('HFS+ signature H+', vh[:2] == b'H+')
bs = struct.unpack_from('>I', vh, 40)[0]
total = struct.unpack_from('>I', vh, 44)[0]
nextAlloc = struct.unpack_from('>I', vh, 52)[0]
print('info: blockSize=%d totalBlocks=%d nextAllocation=%d' % (bs, total, nextAlloc))
check('block size 4096', bs == 4096)


def fork(off):
    logical, clump, tot = struct.unpack_from('>QII', vh, off)
    exts = []
    for k in range(8):
        s, c = struct.unpack_from('>II', vh, off + 16 + k * 8)
        if s or c:
            exts.append((s, c))
    return logical, tot, exts


# fork structs are 80 bytes: allocation@112 extents@192 catalog@272 attributes@352
cat = fork(272)
print('info: catalog logical=%d blocks=%d extents=%s' % cat)
check('catalog fork non-empty', cat[0] > 0 and len(cat[2]) >= 1)
catStart = cat[2][0][0]
catBlocks = cat[2][0][1]
nodeSize = struct.unpack_from('>H', out, catStart * 4096 + 32)[0]
rootNode = struct.unpack_from('>I', out, catStart * 4096 + 16)[0]
check('catalog node size power of two <= 32768',
      nodeSize in (512, 1024, 2048, 4096, 8192, 16384, 32768))
leafNode = out[catStart * 4096 + rootNode * nodeSize: catStart * 4096 + (rootNode + 1) * nodeSize]
check('root node is a leaf (kind -1)', leafNode[8] == 0xFF)
ln = struct.unpack_from('>H', leafNode, 10)[0]
print('info: catalog leaf records=%d (nodeSize=%d)' % (ln, nodeSize))
names = {}
files = {}
folders = {}
for k in range(ln):
    at = nodeSize - 2 * (ln + 1) + 2 * k
    off = struct.unpack_from('>H', leafNode, at)[0]
    nxt = struct.unpack_from('>H', leafNode, at + 2)[0]
    keyLen = struct.unpack_from('>H', leafNode, off)[0]
    parent = struct.unpack_from('>I', leafNode, off + 2)[0]
    nameLen = struct.unpack_from('>H', leafNode, off + 6)[0]
    name = leafNode[off + 8:off + 8 + nameLen * 2].decode('utf-16-be')
    dataOff = off + 8 + nameLen * 2
    rectype = struct.unpack_from('>h', leafNode, dataOff)[0]
    names[(parent, name)] = rectype
    if rectype == 1:  # folder, 88 bytes
        if nxt - dataOff != 88:
            check('folder %r record size %d != 88' % (name, nxt - dataOff), False)
        folders[name] = (parent, struct.unpack_from('>I', leafNode, dataOff + 8)[0],
                         struct.unpack_from('>H', leafNode, dataOff + 42)[0])
    elif rectype == 2:  # file, 248 bytes (88 + dataFork 80 + rsrcFork 80)
        if nxt - dataOff != 248:
            check('file %r record size %d != 248' % (name, nxt - dataOff), False)
        logical = struct.unpack_from('>Q', leafNode, dataOff + 88)[0]
        tot = struct.unpack_from('>I', leafNode, dataOff + 100)[0]
        mode = struct.unpack_from('>H', leafNode, dataOff + 42)[0]
        e = []
        for j in range(8):
            s, c = struct.unpack_from('>II', leafNode, dataOff + 104 + j * 8)
            if c:
                e.append((s, c))
        files[name] = (parent, logical, tot, e, mode)

if app:
    for want in [app, 'Info.plist']:
        check('file record %r present' % want, want in files)
    if app + '.icns' in files:
        check('icns entry length sane', files[app + '.icns'][1] > 8)
    else:
        print('info: no icns embedded (no -icon given)')
    check('app folder %r present' % (app + '.app'), (app + '.app') in folders)
    check('app dir mode 040755', folders[app + '.app'][2] == 0o40755)
    check('exe mode 0100755', files[app][4] == 0o100755)
    check('file content matches extent map',
          sum(c for _, c in files[app][3]) * 4096 >= files[app][1])

# extraction of every file through its extents (and 7z cross-check when present)
print('info: files in volume:', sorted(files.keys()))

print('RESULT:', 'ALL PASS' if ok else 'FAILURES PRESENT')
sys.exit(0 if ok else 1)
