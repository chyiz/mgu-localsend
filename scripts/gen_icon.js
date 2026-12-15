'use strict';
/**
 * Generates a crisp 140x140 PNG icon for apps/localsend/icon.png (zero dependencies, pure Node zlib).
 */
var fs = require('fs');
var path = require('path');
var zlib = require('zlib');

var W = 140;
var H = 140;
var raw = Buffer.alloc((W * 4 + 1) * H);

function blend(idx, r, g, b, a) {
    var alpha = Math.max(0, Math.min(1, a));
    var inv = 1 - alpha;
    raw[idx] = Math.round(r * alpha + raw[idx] * inv);
    raw[idx + 1] = Math.round(g * alpha + raw[idx + 1] * inv);
    raw[idx + 2] = Math.round(b * alpha + raw[idx + 2] * inv);
    raw[idx + 3] = 255;
}

for (var y = 0; y < H; y++) {
    var rowOff = y * (W * 4 + 1);
    raw[rowOff] = 0; // filter: None
    for (var x = 0; x < W; x++) {
        var idx = rowOff + 1 + x * 4;
        // Dark BMW iDrive slate gradient background
        var t = (x * 0.4 + y * 0.6) / W;
        raw[idx] = Math.round(14 + 10 * t);
        raw[idx + 1] = Math.round(24 + 18 * t);
        raw[idx + 2] = Math.round(38 + 26 * t);
        raw[idx + 3] = 255;

        var cx = x - W / 2;
        var cy = y - H / 2;
        var dist = Math.sqrt(cx * cx + cy * cy);

        // Subtle outer accent ring
        if (dist > 54 && dist < 59) {
            blend(idx, 32, 196, 180, 0.35);
        }

        // LocalSend-inspired radiating wave emblem (two teal arcs + bidirectional transfer arrows)
        var angle = Math.atan2(cy, cx);
        // Concentric teal signal arcs (top-left & bottom-right)
        var rings = [
            { r: 42, w: 5.5, col: [26, 206, 188] },
            { r: 28, w: 5.5, col: [48, 224, 206] },
            { r: 14, w: 5.5, col: [110, 242, 228] }
        ];
        for (var k = 0; k < rings.length; k++) {
            var rd = Math.abs(dist - rings[k].r);
            if (rd <= rings[k].w / 2 + 1) {
                // Leave clean diagonal gap for two-way transfer aesthetic
                var deg = (angle * 180) / Math.PI;
                var inArc = (deg > -145 && deg < -35) || (deg > 35 && deg < 145);
                if (inArc) {
                    var edge = Math.max(0, Math.min(1, (rings[k].w / 2 + 0.8 - rd)));
                    blend(idx, rings[k].col[0], rings[k].col[1], rings[k].col[2], edge);
                }
            }
        }

        // Center luminous node
        if (dist <= 7.5) {
            var ce = Math.max(0, Math.min(1, 7.5 - dist + 0.5));
            blend(idx, 235, 255, 252, ce);
        }
    }
}

function crc32(buf) {
    var c = 0xffffffff;
    for (var i = 0; i < buf.length; i++) {
        c ^= buf[i];
        for (var j = 0; j < 8; j++) {
            c = (c >>> 1) ^ (0xedb88320 & -(c & 1));
        }
    }
    return (c ^ 0xffffffff) >>> 0;
}

function chunk(type, data) {
    var out = Buffer.alloc(12 + data.length);
    out.writeUInt32BE(data.length, 0);
    out.write(type, 4, 4, 'ascii');
    data.copy(out, 8);
    out.writeUInt32BE(crc32(out.slice(4, 8 + data.length)), 8 + data.length);
    return out;
}

var ihdr = Buffer.alloc(13);
ihdr.writeUInt32BE(W, 0);
ihdr.writeUInt32BE(H, 4);
ihdr[8] = 8; // bit depth
ihdr[9] = 6; // RGBA
ihdr[10] = 0;
ihdr[11] = 0;
ihdr[12] = 0;

var png = Buffer.concat([
    Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]),
    chunk('IHDR', ihdr),
    chunk('IDAT', zlib.deflateSync(raw, { level: 9 })),
    chunk('IEND', Buffer.alloc(0))
]);

var outPath = path.resolve(__dirname, '..', 'apps', 'localsend', 'icon.png');
fs.writeFileSync(outPath, png);
console.log('Wrote ' + outPath + ' (' + png.length + ' bytes)');
