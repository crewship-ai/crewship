"""Print the run records of a copied state database: a small read-only bbolt walk."""
import json, os, struct, sys
d = open(sys.argv[1], 'rb').read()
def meta(at):
    magic, ver, size, _, root, seq, free, high, tx, _ = struct.unpack_from('<IIIIQQQQQQ', d, at + 16); return (tx, size, root) if magic == 0xED0CDAED else None
first = meta(0); size = first[1] if first else 4096; tx, size, root = max(x for x in (first, meta(size)) if x)
def leaves(at):
    _, flags, count, _ = struct.unpack_from('<QHHI', d, at)
    for i in range(count):
        e = at + 16 + 16 * i
        if flags & 1:
            yield from leaves(struct.unpack_from('<IIQ', d, e)[2] * size)
        else:
            fl, pos, k, v = struct.unpack_from('<IIII', d, e); s = e + pos; yield fl, d[s:s + k], s + k, v
def bucket(at): r = struct.unpack_from('<Q', d, at)[0]; return leaves(at + 16 if r == 0 else r * size)
n = 0
for fl, key, at, _ in leaves(root * size):
    if fl & 1 and key == b'agent_runs':
        for fl2, k, a, v in bucket(at):
            n += 1; x = json.loads(d[a:a + v]); 
            if os.environ.get('RUN') == k.decode(): print(json.dumps({'one': {f: v for f, v in x.items() if any(w in f for w in ('status', 'output', 'stop', 'finish', 'end', 'exec', 'managed', 'start', 'exit'))}}))
            print(json.dumps({'key': k.decode(), **{f: x[f] for f in x if f in ('id', 'status', 'agent_id', 'crew_id', 'chat_id', 'container_id', 'started_at', 'updated_at', 'assignment_id')}}))
print('records', n)
