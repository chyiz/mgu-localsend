'use strict';
/**
 * Generates flat, minimalist 2D icons for MGU LocalSend (zero dependencies, pure Node zlib):
 *   - apps/localsend/icon.png (140x140 transparent canvas with 108x108 curved rounded-square badge)
 *   - apps/localsend/toolbar_icons/tab_{receive,send,settings}.png (63x54 inactive toolbar icons)
 *   - apps/localsend/toolbar_icons/tab_{receive,send,settings}_active.png (63x54 pill-highlighted active icons)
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

function distSegment(px, py, ax, ay, bx, by) {
    var vx = bx - ax, vy = by - ay;
    var wx = px - ax, wy = py - ay;
    var len2 = vx * vx + vy * vy;
    var t = len2 > 0 ? Math.max(0, Math.min(1, (wx * vx + wy * vy) / len2)) : 0;
    var dx = px - (ax + t * vx);
    var dy = py - (ay + t * vy);
    return Math.sqrt(dx * dx + dy * dy);
}

// Signed distance to a centered rounded rectangle of half-size (hx, hy) and corner radius r
// (negative inside, positive outside).
function sdRoundedBox(px, py, hx, hy, r) {
    var qx = Math.abs(px) - (hx - r);
    var qy = Math.abs(py) - (hy - r);
    var ox = Math.max(qx, 0);
    var oy = Math.max(qy, 0);
    return Math.sqrt(ox * ox + oy * oy) + Math.min(Math.max(qx, qy), 0) - r;
}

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

// 1. Minimalist flat app icon (140x140 transparent canvas, 108x108 curved badge with r=26):
//    Fits comfortably inside BMW iDrive 7's curved app-selector focus frame.
function generateAppIcon() {
    var W = 140, H = 140;
    var clear = [0, 0, 0, 0];
    var bg = [18, 30, 40, 1];
    var border = [42, 74, 88, 1];
    var teal = [45, 212, 191, 1];
    var mint = [204, 251, 241, 1];

    return renderSupersampled(W, H, function (x, y) {
        var cx = x - 70;
        var cy = y - 70;

        // 108x108 curved rounded square (half-size 54, radius 26)
        var boxD = sdRoundedBox(cx, cy, 54, 54, 26);
        if (boxD > 0) {
            return clear;
        }
        // Subtle 2px outer rim for clean separation on dark BMW backgrounds
        if (boxD > -2.0) {
            return border;
        }

        var dist = Math.sqrt(cx * cx + cy * cy);
        // Clean flat inner ring (r=36, stroke=5.0)
        if (Math.abs(dist - 36) <= 2.5) {
            return teal;
        }

        // Top right-pointing flat arrow
        var dTop = Math.min(
            distSegment(cx, cy, -16, -9.5, 14.5, -9.5),
            distSegment(cx, cy, 6.5, -17.5, 15.5, -9.5),
            distSegment(cx, cy, 15.5, -9.5, 6.5, -1.5)
        );
        if (dTop <= 3.2) {
            return mint;
        }

        // Bottom left-pointing flat arrow
        var dBot = Math.min(
            distSegment(cx, cy, 16, 9.5, -14.5, 9.5),
            distSegment(cx, cy, -6.5, 17.5, -15.5, 9.5),
            distSegment(cx, cy, -15.5, 9.5, -6.5, 1.5)
        );
        if (dBot <= 3.2) {
            return teal;
        }

        return bg;
    });
}

function receiveGlyphHit(x, y) {
    var d = Math.min(
        distSegment(x, y, 31.5, 12, 31.5, 30.5),
        distSegment(x, y, 23.5, 23, 31.5, 31),
        distSegment(x, y, 39.5, 23, 31.5, 31),
        distSegment(x, y, 18, 32.5, 18, 40),
        distSegment(x, y, 18, 40, 45, 40),
        distSegment(x, y, 45, 40, 45, 32.5)
    );
    return d <= 2.3;
}

function sendGlyphHit(x, y) {
    var d = Math.min(
        distSegment(x, y, 16, 25, 47, 13),
        distSegment(x, y, 47, 13, 35, 41),
        distSegment(x, y, 35, 41, 28, 30),
        distSegment(x, y, 28, 30, 16, 25),
        distSegment(x, y, 28, 30, 45, 15)
    );
    return d <= 2.15;
}

function settingsGlyphHit(x, y) {
    var cx = x - 31.5;
    var cy = y - 27;
    var dist = Math.sqrt(cx * cx + cy * cy);
    if (Math.abs(dist - 8.0) <= 2.35) return true;
    for (var i = 0; i < 6; i++) {
        var ang = (i * Math.PI) / 3;
        var ax = Math.cos(ang) * 10.0, ay = Math.sin(ang) * 10.0;
        var bx = Math.cos(ang) * 14.5, by = Math.sin(ang) * 14.5;
        if (distSegment(cx, cy, ax, ay, bx, by) <= 2.8) return true;
    }
    return false;
}

// 2. BMW Toolbar Icons (63x54):
//    Inactive: crisp muted silver-white glyph on transparent background.
//    Active:   vibrant LocalSend-teal rounded pill highlight with pure-white glyph inside.
function generateToolbarIcon(glyphFn, active) {
    var clear = [0, 0, 0, 0];
    var inactiveFg = [206, 216, 226, 1];
    var activeFg = [255, 255, 255, 1];
    var pillBg = [26, 168, 154, 1];
    var pillRim = [68, 224, 206, 1];

    return renderSupersampled(63, 54, function (x, y) {
        if (glyphFn(x, y)) {
            return active ? activeFg : inactiveFg;
        }
        if (active) {
            var d = sdRoundedBox(x - 31.5, y - 27, 29, 23, 11.5);
            if (d <= 0) {
                return d > -1.5 ? pillRim : pillBg;
            }
        }
        return clear;
    });
}

var appDir = path.resolve(__dirname, '..', 'apps', 'localsend');
var resDir = path.join(appDir, 'toolbar_icons');
fs.mkdirSync(resDir, { recursive: true });

var outputs = [
    [path.join(appDir, 'icon.png'), generateAppIcon()],
    [path.join(resDir, 'tab_receive.png'), generateToolbarIcon(receiveGlyphHit, false)],
    [path.join(resDir, 'tab_receive_active.png'), generateToolbarIcon(receiveGlyphHit, true)],
    [path.join(resDir, 'tab_send.png'), generateToolbarIcon(sendGlyphHit, false)],
    [path.join(resDir, 'tab_send_active.png'), generateToolbarIcon(sendGlyphHit, true)],
    [path.join(resDir, 'tab_settings.png'), generateToolbarIcon(settingsGlyphHit, false)],
    [path.join(resDir, 'tab_settings_active.png'), generateToolbarIcon(settingsGlyphHit, true)]
];

outputs.forEach(function (pair) {
    fs.writeFileSync(pair[0], pair[1]);
    console.log('Wrote ' + path.relative(path.resolve(__dirname, '..'), pair[0]) + ' (' + pair[1].length + ' bytes)');
});
