'use strict';
/**
 * Generates flat, minimalist 2D icons for MGU LocalSend (zero dependencies, pure Node zlib):
 *   - apps/localsend/icon.png (140x140 app tile icon)
 *   - apps/localsend/resources/tab_receive.png (63x54 BMW toolbar icon)
 *   - apps/localsend/resources/tab_send.png (63x54 BMW toolbar icon)
 *   - apps/localsend/resources/tab_settings.png (63x54 BMW toolbar icon)
 */
var fs = require('fs');
var path = require('path');
var zlib = require('zlib');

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

function pngChunk(type, data) {
    var out = Buffer.alloc(12 + data.length);
    out.writeUInt32BE(data.length, 0);
    out.write(type, 4, 4, 'ascii');
    data.copy(out, 8);
    out.writeUInt32BE(crc32(out.slice(4, 8 + data.length)), 8 + data.length);
    return out;
}

function encodePNG(w, h, rgba) {
    var raw = Buffer.alloc((w * 4 + 1) * h);
    for (var y = 0; y < h; y++) {
        var rowOff = y * (w * 4 + 1);
        raw[rowOff] = 0;
        rgba.copy(raw, rowOff + 1, y * w * 4, (y + 1) * w * 4);
    }
    var ihdr = Buffer.alloc(13);
    ihdr.writeUInt32BE(w, 0);
    ihdr.writeUInt32BE(h, 4);
    ihdr[8] = 8; // bit depth
    ihdr[9] = 6; // RGBA
    return Buffer.concat([
        Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]),
        pngChunk('IHDR', ihdr),
        pngChunk('IDAT', zlib.deflateSync(raw, { level: 9 })),
        pngChunk('IEND', Buffer.alloc(0))
    ]);
}

// Signed distance to a line segment from (ax, ay) to (bx, by)
function distSegment(px, py, ax, ay, bx, by) {
    var vx = bx - ax, vy = by - ay;
    var wx = px - ax, wy = py - ay;
    var len2 = vx * vx + vy * vy;
    var t = len2 > 0 ? Math.max(0, Math.min(1, (wx * vx + wy * vy) / len2)) : 0;
    var dx = px - (ax + t * vx);
    var dy = py - (ay + t * vy);
    return Math.sqrt(dx * dx + dy * dy);
}

// 4x4 supersampled anti-aliased rasterizer
function renderSupersampled(w, h, sampleFn) {
    var buf = Buffer.alloc(w * h * 4);
    var sub = 4;
    var inv = 1 / (sub * sub);
    for (var y = 0; y < h; y++) {
        for (var x = 0; x < w; x++) {
            var r = 0, g = 0, b = 0, a = 0;
            for (var sy = 0; sy < sub; sy++) {
                for (var sx = 0; sx < sub; sx++) {
                    var c = sampleFn(x + (sx + 0.5) / sub, y + (sy + 0.5) / sub);
                    r += c[0] * c[3];
                    g += c[1] * c[3];
                    b += c[2] * c[3];
                    a += c[3];
                }
            }
            var outA = a * inv;
            var idx = (y * w + x) * 4;
            if (outA > 0.001) {
                buf[idx] = Math.round(r / a);
                buf[idx + 1] = Math.round(g / a);
                buf[idx + 2] = Math.round(b / a);
                buf[idx + 3] = Math.round(outA * 255);
            }
        }
    }
    return encodePNG(w, h, buf);
}

// 1. Minimalist flat app icon (140x140):
//    Flat deep slate background + crisp bold flat teal circle framing two clean opposing arrows.
function generateAppIcon() {
    var W = 140, H = 140;
    var bg = [18, 29, 38, 1];
    var teal = [45, 212, 191, 1];
    var mint = [204, 251, 241, 1];

    return renderSupersampled(W, H, function (x, y) {
        var cx = x - 70;
        var cy = y - 70;
        var dist = Math.sqrt(cx * cx + cy * cy);

        // Clean flat outer ring (r=49, stroke=6.5)
        if (Math.abs(dist - 49) <= 3.25) {
            return teal;
        }

        // Top right-pointing bold rounded arrow: shaft (-22, -13) -> (20, -13) + head (9, -24) -> (22, -13) -> (9, -2)
        var dTop = Math.min(
            distSegment(cx, cy, -22, -13, 20, -13),
            distSegment(cx, cy, 9, -24, 21, -13),
            distSegment(cx, cy, 21, -13, 9, -2)
        );
        if (dTop <= 4.3) {
            return mint;
        }

        // Bottom left-pointing bold rounded arrow: shaft (22, 13) -> (-20, 13) + head (-9, 24) -> (-21, 13) -> (-9, 2)
        var dBot = Math.min(
            distSegment(cx, cy, 22, 13, -20, 13),
            distSegment(cx, cy, -9, 24, -21, 13),
            distSegment(cx, cy, -21, 13, -9, 2)
        );
        if (dBot <= 4.3) {
            return teal;
        }

        return bg;
    });
}

// 2. BMW Toolbar Icon: Receive (63x54, transparent bg, clean white downward arrow into tray)
function generateToolbarReceive() {
    var fg = [238, 242, 246, 1];
    var clear = [0, 0, 0, 0];
    return renderSupersampled(63, 54, function (x, y) {
        var d = Math.min(
            // Downward arrow shaft + chevron
            distSegment(x, y, 31.5, 11, 31.5, 31),
            distSegment(x, y, 23, 23, 31.5, 31.5),
            distSegment(x, y, 40, 23, 31.5, 31.5),
            // Clean U-shaped receiving tray
            distSegment(x, y, 17, 33, 17, 41),
            distSegment(x, y, 17, 41, 46, 41),
            distSegment(x, y, 46, 41, 46, 33)
        );
        return d <= 2.35 ? fg : clear;
    });
}

// 3. BMW Toolbar Icon: Send (63x54, transparent bg, clean upward-right transfer arrow + tray)
function generateToolbarSend() {
    var fg = [238, 242, 246, 1];
    var clear = [0, 0, 0, 0];
    return renderSupersampled(63, 54, function (x, y) {
        // Minimalist geometric paper-plane outline
        var d = Math.min(
            distSegment(x, y, 15, 25, 48, 12),
            distSegment(x, y, 48, 12, 35, 42),
            distSegment(x, y, 35, 42, 28, 30),
            distSegment(x, y, 28, 30, 15, 25),
            distSegment(x, y, 28, 30, 46, 14)
        );
        return d <= 2.2 ? fg : clear;
    });
}

// 4. BMW Toolbar Icon: Settings (63x54, transparent bg, clean 6-tooth gear)
function generateToolbarSettings() {
    var fg = [238, 242, 246, 1];
    var clear = [0, 0, 0, 0];
    return renderSupersampled(63, 54, function (x, y) {
        var cx = x - 31.5;
        var cy = y - 27;
        var dist = Math.sqrt(cx * cx + cy * cy);
        // Inner ring
        if (Math.abs(dist - 8.5) <= 2.4) return fg;
        // 6 crisp radial teeth
        for (var i = 0; i < 6; i++) {
            var ang = (i * Math.PI) / 3;
            var ax = Math.cos(ang) * 10.5, ay = Math.sin(ang) * 10.5;
            var bx = Math.cos(ang) * 15.2, by = Math.sin(ang) * 15.2;
            if (distSegment(cx, cy, ax, ay, bx, by) <= 2.9) return fg;
        }
        return clear;
    });
}

var appDir = path.resolve(__dirname, '..', 'apps', 'localsend');
var resDir = path.join(appDir, 'toolbar_icons');
fs.mkdirSync(resDir, { recursive: true });

var outputs = [
    [path.join(appDir, 'icon.png'), generateAppIcon()],
    [path.join(resDir, 'tab_receive.png'), generateToolbarReceive()],
    [path.join(resDir, 'tab_send.png'), generateToolbarSend()],
    [path.join(resDir, 'tab_settings.png'), generateToolbarSettings()]
];

outputs.forEach(function (pair) {
    fs.writeFileSync(pair[0], pair[1]);
    console.log('Wrote ' + path.relative(path.resolve(__dirname, '..'), pair[0]) + ' (' + pair[1].length + ' bytes)');
});
