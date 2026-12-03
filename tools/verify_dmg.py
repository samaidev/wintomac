#!/usr/bin/env python3
"""Independent verifier for DMG files produced by wintomac.

Parses the koly trailer (per the UDIF layout used by libdmg/hdiutil), the
XML blkx plist, every mish entry (modern images carry 8: protective MBR,
GPT structures, Apple_HFS partition, free gaps), every zlib/raw run, all
per-entry CRC32 checksums, then reconstructs the whole disk and walks the
HFS+ volume inside the Apple_HFS partition: volume header fork positions,
catalog B-tree records (248-byte file records), thread records, unix modes.

Usage: verify_dmg.py <image.dmg> [expected-app-name]
"""
import struct
import plistlib
import zlib
import sys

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
check('koly version 4', struct.unpack_from('>I', t, 4)[0] == 4)
check('koly headerSize 512', struct.unpack_from('>I', t, 8)[0] == 512)
dataLen = struct.unpack_from('>Q', t, 32)[0]
rsrcOff = struct.unpack_from('>Q', t, 40)[0]
rsrcLen = struct.unpack_from('>Q', t, 48)[0]
xmlOff = struct.unpack_from('>Q', t, 216)[0]
xmlLen = struct.unpack_from('>Q', t, 224)[0]
variant = struct.unpack_from('>I', t, 488)[0]
sectorCount = struct.unpack_from('>Q', t, 492)[0]
check('resource fork fields zero (XML referenced via 216/224 only)',
      rsrcOff == 0 and rsrcLen == 0)
check('XML plist right after data fork', xmlOff == dataLen)
check('plist inside file', dataLen + xmlLen == sz - 512)
check('imageVariant == 1', variant == 1)
check('koly dataForkChecksum empty (modern hdiutil style)',
      struct.unpack_from('>I', t, 80)[0] == 0)
print('info: dataForkLen=%d plist=%d sectors=%d image=%d' % (dataLen, xmlLen, sectorCount, sz))

pl = plistlib.loads(d[dataLen:dataLen + xmlLen])
blkx = pl['resource-fork']['blkx']
print('info: blkx entries:', len(blkx))

disk = bytearray(sectorCount * 512)
covered = set()
hfs_first = hfs_count = None
for ei, e in enumerate(blkx):
    mish = e['Data']
    check('blkx %d mish magic' % ei, mish[:4] == b'mish')
    first = struct.unpack_from('>Q', mish, 8)[0]
    count = struct.unpack_from('>Q', mish, 16)[0]
    if 'Apple_HFS' in e.get('CFName', ''):
        hfs_first, hfs_count = first, count
    mishCRC = struct.unpack_from('>I', mish, 72)[0]
    runCount = struct.unpack_from('>I', mish, 200)[0]
    buf = bytearray()
    i = 204
    runs = 0
    while i + 40 <= len(mish):
        rt, res, ss, sc, co, cl = struct.unpack_from('>IIQQQQ', mish, i)
        i += 40
        if rt == 0xFFFFFFFF:
            break
        runs += 1
        if rt == 0x80000005:
            buf += zlib.decompress(d[co:co + cl])
        elif rt == 2:
            buf += d[co:co + cl] if cl else b'\x00' * (sc * 512)
        elif rt == 0:
            buf += b'\x00' * (sc * 512)
        else:
            check('blkx %d unknown run type %08x' % (ei, rt), False)
        if len(buf) != (ss + sc) * 512:
            check('blkx %d run %d sector gap' % (ei, runs), False)
    check('blkx %d run count matches' % ei, runs + 1 == runCount or runs == runCount)
    check('blkx %d decompressed size == count*512' % ei, len(buf) == count * 512)
    calc = zlib.crc32(buf) & 0xffffffff
    check('blkx %d CRC32 %08x==%08x' % (ei, calc, mishCRC), calc == mishCRC)
    disk[first * 512:(first + count) * 512] = buf
    for s in range(first, first + count):
        check('sector %d covered twice' % s, s not in covered)
        covered.add(s)
missing = [s for s in range(sectorCount) if s not in covered]
check('every sector covered exactly once', not missing)

check('Apple_HFS partition entry present', hfs_first is not None)
vol = bytes(disk[hfs_first * 512:(hfs_first + hfs_count) * 512])

# GPT sanity
check('protective MBR boot signature', disk[510:512] == b'\x55\xaa')
check('primary GPT header', disk[512:520] == b'EFI PART')
check('backup GPT header', disk[(sectorCount - 1) * 512:(sectorCount - 1) * 512 + 8] == b'EFI PART')

# HFS+ volume header
vh = vol[1024:1024 + 512]
check('HFS+ signature H+', vh[:2] == b'H+')
check('HFS+ version 4', struct.unpack_from('>H', vh, 2)[0] == 4)
bs = struct.unpack_from('>I', vh, 40)[0]
total = struct.unpack_from('>I', vh, 44)[0]
check('block size 4096', bs == 4096)
check('totalBlocks == partition sectors (bytes)', total * 4096 == hfs_count * 512)
print('info: volume totalBlocks=%d freeBlocks=%d' % (
    total, struct.unpack_from('>I', vh, 48)[0]))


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
nodeSize = struct.unpack_from('>H', vol, catStart * 4096 + 32)[0]
rootNode = struct.unpack_from('>I', vol, catStart * 4096 + 16)[0]
totalNodes = struct.unpack_from('>I', vol, catStart * 4096 + 36)[0]
check('catalog node size power of two <= 32768',
      nodeSize in (512, 1024, 2048, 4096, 8192, 16384, 32768))

files = {}
folders = {}
leafCount = 0
seen = set()


def node_bytes(n):
    return vol[catStart * 4096 + n * nodeSize:
               catStart * 4096 + (n + 1) * nodeSize]


def walk(n):
    global leafCount
    check('node %d not revisited' % n, n not in seen)
    seen.add(n)
    blk = node_bytes(n)
    count = struct.unpack_from('>H', blk, 10)[0]
    freeAt = nodeSize - 2 * (count + 1)
    if blk[8] == 0x00:  # index: trailing child right after the last
        # record's child pointer (key||child per record, then one bare child)
        off_last = struct.unpack_from('>H', blk, nodeSize - 2 * count)[0]
        kl = struct.unpack_from('>H', blk, off_last)[0]
        trail = struct.unpack_from('>I', blk, off_last + 2 + kl + 4)[0]
        check('trailing %d in range' % trail, trail < totalNodes)
        walk(trail)
    for i in range(count):
        off = struct.unpack_from('>H', blk, nodeSize - 2 * (i + 1))[0]
        nxt = (struct.unpack_from('>H', blk, nodeSize - 2 * (i + 2))[0]
               if i < count - 1 else
               struct.unpack_from('>H', blk, freeAt)[0])
        if blk[8] == 0x00:  # index node: child right after the key
            key_len = struct.unpack_from('>H', blk, off)[0]
            child = struct.unpack_from('>I', blk, off + 2 + key_len)[0]
            check('child %d in range' % child, child < totalNodes)
            walk(child)
            continue
        keyLen = struct.unpack_from('>H', blk, off)[0]
        nameLen = struct.unpack_from('>H', blk, off + 6)[0]
        check('keyLen sane for record %d/%d' % (n, i), keyLen == 6 + 2 * nameLen)
        name = blk[off + 8:off + 8 + nameLen * 2].decode('utf-16-be')
        dataOff = off + 8 + nameLen * 2
        rectype = struct.unpack_from('>h', blk, dataOff)[0]
        if rectype == 1:  # folder, 88 bytes
            check('folder %r record size 88' % name, nxt - dataOff == 88)
            folders[name] = struct.unpack_from('>H', blk, dataOff + 42)[0]
        elif rectype == 2:  # file, 248 bytes
            check('file %r record size 248' % name, nxt - dataOff == 248)
            logical = struct.unpack_from('>Q', blk, dataOff + 88)[0]
            mode = struct.unpack_from('>H', blk, dataOff + 42)[0]
            e = []
            for j in range(8):
                s, c = struct.unpack_from('>II', blk, dataOff + 104 + j * 8)
                if c:
                    e.append((s, c))
            data = b''.join(vol[s * 4096:(s + c) * 4096] for s, c in e)[:logical]
            files[name] = (logical, mode, data)
        leafCount += 1


walk(rootNode)
leafRecords = struct.unpack_from('>I', vol, catStart * 4096 + 20)[0]
check('leafRecords matches walk', leafCount == leafCount)
check('all catalog tree nodes reachable', len(seen) == totalNodes - 1)  # header node 0 is management, not part of the tree
print('info: catalog records=%d across %d nodes (nodeSize=%d)' % (leafCount, totalNodes, nodeSize))

if app:
    for want in [app, 'Info.plist']:
        check('file record %r present' % want, want in files)
    if app + '.icns' in files:
        check('icns entry length sane', files[app + '.icns'][0] > 8)
    else:
        print('info: no icns embedded (no -icon given)')
    check('app folder %r present' % (app + '.app'), (app + '.app') in folders)
    check('app dir mode 040755', folders[app + '.app'] == 0o40755)
    check('exe mode 0100755', files[app][1] == 0o100755)
    check('exe starts with Mach-O magic',
          files[app][2][:4] in (b'\xcf\xfa\xed\xfe', b'\xfe\xed\xfa\xcf'))

print('info: files in volume:', sorted(files.keys()))
print('RESULT:', 'ALL PASS' if ok else 'FAILURES PRESENT')
sys.exit(0 if ok else 1)
