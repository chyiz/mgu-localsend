'use strict';
/**
 * MGU Store health check for mgu-localsend (runs under Node 8.16.2).
 * Connects to /run/mgu-localsend/localsend.sock (triggering socket activation),
 * verifies the daemon answers ping cleanly (whether idle or active), and exits 0.
 */
var net = require('net');

var SOCK = process.env.MGU_LOCALSEND_SOCK || '/run/mgu-localsend/localsend.sock';
function validatePingReply(msg) {
    if (!msg || !msg.ok) {
        return { ok: false, message: (msg && msg.error) || 'ping returned ok=false' };
    }
    if (!msg.state || typeof msg.state.active !== 'boolean') {
        return { ok: false, message: 'ping reply missing state' };
    }
    var mode = msg.state.active ? 'active' : 'on-demand idle';
    return { ok: true, message: 'mgu-localsend ' + (msg.version || '') + ' ok (' + mode + ')' };
}

function runCheck() {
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
                var res = validatePingReply(msg);
                if (!res.ok) {
                    fail(res.message);
                    return;
                }
                ok(res.message);
                return;
            }
        }
    });
}

module.exports = { validatePingReply: validatePingReply };

if (require.main === module) {
    runCheck();
}
