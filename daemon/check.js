'use strict';
/**
 * MGU Store health check for mgu-localsend (runs under Node 8.16.2).
 * Connects to /run/mgu-localsend/localsend.sock (triggering socket activation),
 * verifies the daemon answers ping cleanly with sharing OFF by default, and exits 0.
 */
var net = require('net');

var SOCK = process.env.MGU_LOCALSEND_SOCK || '/run/mgu-localsend/localsend.sock';
var done = false;

function fail(msg) {
    if (done) return;
    done = true;
    process.stderr.write('mgu-localsend check failed: ' + msg + '\n');
    process.exit(1);
}

function ok(msg) {
    if (done) return;
    done = true;
    process.stdout.write(msg + '\n');
    process.exit(0);
}

var timer = setTimeout(function () {
    fail('timed out waiting for ping reply on ' + SOCK);
}, 5000);

var sock = net.createConnection(SOCK);
var buf = '';
sock.setEncoding('utf8');

sock.on('error', function (err) {
    clearTimeout(timer);
    fail(err && err.message ? err.message : String(err));
});

sock.on('connect', function () {
    sock.write(JSON.stringify({ rid: 'check', op: 'ping' }) + '\n');
});

sock.on('data', function (chunk) {
    buf += chunk;
    var nl;
    while ((nl = buf.indexOf('\n')) >= 0) {
        var line = buf.slice(0, nl).trim();
        buf = buf.slice(nl + 1);
        if (!line) continue;
        var msg;
        try { msg = JSON.parse(line); } catch (e) { continue; }
        if (msg && msg.type === 'reply' && msg.rid === 'check') {
            clearTimeout(timer);
            try { sock.end(); } catch (e) {}
            if (!msg.ok) {
                fail(msg.error || 'ping returned ok=false');
                return;
            }
            if (msg.state && msg.state.active === true) {
                fail('expected sharing inactive at startup');
                return;
            }
            ok('mgu-localsend ' + (msg.version || '') + ' ok (on-demand idle)');
            return;
        }
    }
});
