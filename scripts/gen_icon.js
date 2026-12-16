'use strict';
/**
 * Generates flat, minimalist 2D icons for MGU LocalSend (zero dependencies, pure Node zlib):
 *   - apps/localsend/icon.png (140x140 transparent canvas with 108x108 curved rounded-square badge)
 *   - apps/localsend/toolbar_icons/tab_{receive,send,settings}.png (63x54 muted outline inactive icons)
 *   - apps/localsend/toolbar_icons/tab_{receive,send,settings}_active.png (63x54 BMW Ice-Blue glowing active icons)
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

function cross2(ax, ay, bx, by, px, py) {
    return (bx - ax) * (py - ay) - (by - ay) * (px - ax);
}

function inTri(px, py, ax, ay, bx, by, cx, cy) {
    var d1 = cross2(ax, ay, bx, by, px, py);
    var d2 = cross2(bx, by, cx, cy, px, py);
    var d3 = cross2(cx, cy, ax, ay, px, py);
    return !(((d1 < 0) || (d2 < 0) || (d3 < 0)) && ((d1 > 0) || (d2 > 0) || (d3 > 0)));
}

function receiveGlyphDist(x, y, active) {
    var d = Math.min(
        distSegment(x, y, 31.5, 11.0, 31.5, 29.5),
        distSegment(x, y, 22.8, 21.2, 31.5, 30.2),
        distSegment(x, y, 40.2, 21.2, 31.5, 30.2),
        distSegment(x, y, 16.5, 31.5, 16.5, 40.5),
        distSegment(x, y, 16.5, 40.5, 46.5, 40.5),
        distSegment(x, y, 46.5, 40.5, 46.5, 31.5)
    );
    if (active) {
        if (inTri(x, y, 23.4, 21.2, 39.6, 21.2, 31.5, 30.8)) return -1;
        return d - 2.65;
    }
    return d - 2.15;
}

function sendGlyphDist(x, y, active) {
    var d = Math.min(
        distSegment(x, y, 14.5, 25.5, 48.0, 12.5),
        distSegment(x, y, 48.0, 12.5, 35.5, 41.5),
        distSegment(x, y, 35.5, 41.5, 28.0, 30.5),
        distSegment(x, y, 28.0, 30.5, 14.5, 25.5),
        distSegment(x, y, 28.0, 30.5, 45.5, 14.5)
    );
    if (active) {
        var inside = inTri(x, y, 14.5, 25.5, 48.0, 12.5, 28.0, 30.5) ||
                     inTri(x, y, 48.0, 12.5, 35.5, 41.5, 28.0, 30.5);
        var fold = distSegment(x, y, 27.0, 31.0, 42.5, 16.5);
        if (inside && fold > 2.3) return -1;
        if (inside && fold <= 2.3) return 2.3 - fold;
        return d - 1.5;
    }
    return d - 2.05;
}

function settingsGlyphDist(x, y, active) {
    var cx = x - 31.5;
    var cy = y - 27.0;
    var dist = Math.sqrt(cx * cx + cy * cy);
    var minD = active
        ? Math.max(dist - 10.6, 4.9 - dist)
        : Math.abs(dist - 8.2) - 2.15;
    for (var i = 0; i < 6; i++) {
        var ang = (i * Math.PI) / 3;
        var ax = Math.cos(ang) * 9.3, ay = Math.sin(ang) * 9.3;
        var bx = Math.cos(ang) * 14.8, by = Math.sin(ang) * 14.8;
        var td = distSegment(cx, cy, ax, ay, bx, by) - (active ? 3.2 : 2.55);
        if (td < minD) minD = td;
    }
    return minD;
}

// 2. BMW Toolbar Icons (63x54, pure transparent background — no background box):
//    Inactive: muted cool silver-grey outline glyph (#8A94A2 @ 78%).
//    Active:   bold filled BMW Ice-Blue glyph (#4CC6FF) with a subtle soft cyan glow.
function generateToolbarIcon(distFn, active) {
    var clear = [0, 0, 0, 0];
    var inactiveFg = [138, 148, 162, 0.78];
    var activeFg = [76, 198, 255, 1.0];

    return renderSupersampled(63, 54, function (x, y) {
        var d = distFn(x, y, active);
        if (d <= 0) {
            return active ? activeFg : inactiveFg;
        }
        if (active && d < 6.0) {
            var ga = Math.pow(1 - d / 6.0, 2.3) * 0.28;
            return [56, 180, 255, ga];
        }
        return clear;
    });
}

var appDir = path.resolve(__dirname, '..', 'apps', 'localsend');
var resDir = path.join(appDir, 'toolbar_icons');
fs.mkdirSync(resDir, { recursive: true });

var outputs = [
    [path.join(appDir, 'icon.png'), generateAppIcon()],
    [path.join(resDir, 'tab_receive.png'), generateToolbarIcon(receiveGlyphDist, false)],
    [path.join(resDir, 'tab_receive_active.png'), generateToolbarIcon(receiveGlyphDist, true)],
    [path.join(resDir, 'tab_send.png'), generateToolbarIcon(sendGlyphDist, false)],
    [path.join(resDir, 'tab_send_active.png'), generateToolbarIcon(sendGlyphDist, true)],
    [path.join(resDir, 'tab_settings.png'), generateToolbarIcon(settingsGlyphDist, false)],
    [path.join(resDir, 'tab_settings_active.png'), generateToolbarIcon(settingsGlyphDist, true)]
];

outputs.forEach(function (pair) {
    fs.writeFileSync(pair[0], pair[1]);
    console.log('Wrote ' + path.relative(path.resolve(__dirname, '..'), pair[0]) + ' (' + pair[1].length + ' bytes)');
});
