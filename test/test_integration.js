'use strict';
/**
 * Cross-language integration test: drives two real compiled Go mgu-localsend
 * daemons over Unix domain sockets using the real JS client library
 * (client/mgu_localsend_client.js), verifying:
 *   1. probeService (apiVersion, capabilities, minApi)
 *   2. Peer discovery via HTTPS /api/localsend/v2/register
 *   3. End-to-end sendFile + respondIncoming({ trust: false }) + transfer_done + byte verification
 *   4. End-to-end quickSend (C-1 regression) + respondIncoming({ trust: true }) + trust persistence
 *   5. Client disconnect lease cleanup
 *
 * Strict Node 8.16.2 (ES2017) compatible.
 */
var assert = require('assert');
var cp = require('child_process');
var crypto = require('crypto');
var fs = require('fs');
var https = require('https');
var net = require('net');
var path = require('path');

var ls = require('../client/mgu_localsend_client');
var mkdirpSync = require('../apps/localsend/local_files').mkdirpSync;

function rmrfSync(target) {
    if (!target || !fs.existsSync(target)) return;
    var st = fs.lstatSync(target);
    if (st.isDirectory() && !st.isSymbolicLink()) {
        var entries = fs.readdirSync(target);
        for (var i = 0; i < entries.length; i++) {
            rmrfSync(path.join(target, entries[i]));
        }
        fs.rmdirSync(target);
    } else {
        fs.unlinkSync(target);
    }
}

function getFreePort() {
    return new Promise(function (resolve, reject) {
        var srv = net.createServer();
        srv.on('error', reject);
        srv.listen(0, '127.0.0.1', function () {
            var port = srv.address().port;
            srv.close(function () { resolve(port); });
        });
    });
}

function sleep(ms) {
    return new Promise(function (resolve) { setTimeout(resolve, ms); });
}

function waitForProbe(socketPath, timeoutMs) {
    var deadline = Date.now() + (timeoutMs || 10000);
    function attempt() {
        return ls.probeService({ socketPath: socketPath, timeoutMs: 1000, minApi: 1 }).then(function (info) {
            if (info && info.available) return info;
            if (Date.now() >= deadline) {
                throw new Error('Timed out waiting for daemon at ' + socketPath + ' (last=' + JSON.stringify(info) + ')');
            }
            return sleep(100).then(attempt);
        });
    }
    return attempt();
}

function waitForEvent(emitter, eventName, predicate, timeoutMs, label) {
    return new Promise(function (resolve, reject) {
        var timer = setTimeout(function () {
            emitter.removeListener(eventName, onEv);
            reject(new Error('Timed out waiting for ' + (label || eventName)));
        }, timeoutMs || 15000);
        function onEv(payload) {
            var matched = false;
            try { matched = !predicate || !!predicate(payload); } catch (e) { matched = false; }
            if (matched) {
                clearTimeout(timer);
                emitter.removeListener(eventName, onEv);
                resolve(payload);
            }
        }
        emitter.on(eventName, onEv);
    });
}

function postRegister(port, dto) {
    return new Promise(function (resolve, reject) {
        var body = Buffer.from(JSON.stringify(dto), 'utf8');
        var req = https.request({
            hostname: '127.0.0.1',
            port: port,
            path: '/api/localsend/v2/register',
            method: 'POST',
            rejectUnauthorized: false,
            headers: {
                'Content-Type': 'application/json',
                'Content-Length': body.length
            }
        }, function (res) {
            var chunks = [];
            res.on('data', function (c) { chunks.push(c); });
            res.on('end', function () {
                if (res.statusCode >= 200 && res.statusCode < 300) {
                    resolve(Buffer.concat(chunks).toString('utf8'));
                } else {
                    reject(new Error('POST /register HTTP ' + res.statusCode + ': ' + Buffer.concat(chunks).toString('utf8')));
                }
            });
        });
        req.on('error', reject);
        req.write(body);
        req.end();
    });
}

function setupOapDir(oapRoot, uid) {
    var appData = path.join(oapRoot, 'oap_' + uid, 'data');
    var regDir = path.join(oapRoot, 'oap_12201', 'data', 'apps');
    mkdirpSync(appData);
    mkdirpSync(regDir);
    fs.writeFileSync(
        path.join(regDir, 'localsend.json'),
        JSON.stringify({ userId: uid, appId: 'localsend' }) + '\n',
        'utf8'
    );
    return appData;
}

function spawnDaemon(binPath, opts) {
    var args = [
        '--no-nft',
        '--iface', '127.0.0.1',
        '--port', String(opts.port),
        '--socket', opts.sock,
        '--data-dir', opts.dataDir,
        '--oap-root', opts.oapRoot,
        '--idle-exit', '0'
    ];
    var child = cp.spawn(binPath, args, { stdio: ['ignore', 'pipe', 'pipe'] });
    var stderrBuf = '';
    child.stderr.on('data', function (d) { stderrBuf += d.toString('utf8'); });
    child.stdout.on('data', function (d) { stderrBuf += d.toString('utf8'); });
    child._getLogs = function () { return stderrBuf; };
    return child;
}

function stopChild(child) {
    return new Promise(function (resolve) {
        if (!child || child.exitCode !== null || child.killed) {
            resolve();
            return;
        }
        var done = false;
        function finish() {
            if (done) return;
            done = true;
            resolve();
        }
        child.once('exit', finish);
        try { child.kill('SIGTERM'); } catch (e) { finish(); }
        setTimeout(function () {
            if (!done) {
                try { child.kill('SIGKILL'); } catch (e) {}
                finish();
            }
        }, 3000);
    });
}

async function run() {
    var passed = 0;
    function ok(name) {
        passed += 1;
        console.log('  PASS:', name);
    }

    var repoRoot = path.resolve(__dirname, '..');
    var shortTag = 'mgu-ls-int-' + process.pid + '-' + crypto.randomBytes(3).toString('hex');
    var tmpRoot = path.join('/tmp', shortTag);
    mkdirpSync(tmpRoot);

    var binPath = process.env.MGU_LOCALSEND_BIN || '';
    var builtBin = false;
    var daemonA = null;
    var daemonB = null;
    var clientA = null;
    var clientB = null;
    var observer = null;

    try {
        if (!binPath || !fs.existsSync(binPath)) {
            binPath = path.join(tmpRoot, 'mgu-localsend');
            cp.execFileSync('go', ['-C', path.join(repoRoot, 'daemon'), 'build', '-tags', 'headless', '-o', binPath, '.'], {
                stdio: 'inherit'
            });
            builtBin = true;
        }

        var uid = typeof process.getuid === 'function' ? process.getuid() : 0;
        var portA = await getFreePort();
        var portB = await getFreePort();

        var sockA = path.join(tmpRoot, 'a.sock');
        var sockB = path.join(tmpRoot, 'b.sock');
        var dataA = path.join(tmpRoot, 'dataA');
        var dataB = path.join(tmpRoot, 'dataB');
        var oapA = path.join(tmpRoot, 'oapA');
        var oapB = path.join(tmpRoot, 'oapB');
        var appDataA = setupOapDir(oapA, uid);
        var appDataB = setupOapDir(oapB, uid);

        daemonA = spawnDaemon(binPath, { port: portA, sock: sockA, dataDir: dataA, oapRoot: oapA });
        daemonB = spawnDaemon(binPath, { port: portB, sock: sockB, dataDir: dataB, oapRoot: oapB });

        // 1. probeService verifies apiVersion and capabilities on real daemon
        var infoA = await waitForProbe(sockA, 10000);
        var infoB = await waitForProbe(sockB, 10000);
        assert.strictEqual(infoA.available, true);
        assert.strictEqual(infoA.compatible, true);
        assert.strictEqual(infoA.apiVersion >= 1, true);
        assert.strictEqual(Array.isArray(infoA.capabilities), true);
        assert.ok(infoA.capabilities.indexOf('send_multi') >= 0);
        assert.ok(infoA.capabilities.indexOf('receive_exclusive') >= 0);
        assert.ok(infoA.capabilities.indexOf('trust_choice') >= 0);
        assert.ok(infoA.capabilities.indexOf('seq_state') >= 0);
        assert.ok(infoA.capabilities.indexOf('error_codes') >= 0);
        assert.strictEqual(infoB.available, true);
        ok('probeService verifies apiVersion and capabilities against live Go daemons');

        // 2. Connect real JS clients, start discovery on A and receive on B, register B on A
        clientA = new ls.LocalSendClient({ socketPath: sockA, autoReconnect: false });
        clientB = new ls.LocalSendClient({ socketPath: sockB, autoReconnect: false });
        var stateAReady = waitForEvent(clientA, 'state', null, 5000, 'clientA initial state');
        var stateBReady = waitForEvent(clientB, 'state', null, 5000, 'clientB initial state');
        clientA.start();
        clientB.start();
        await Promise.all([stateAReady, stateBReady]);

        await clientB.startReceive({ durationSec: 120, destSubdir: 'received', appName: 'PeerB' });
        await clientA.startDiscovery(120);

        var fpA = clientA.state.fingerprint;
        var fpB = clientB.state.fingerprint;
        assert.ok(fpA && fpB && fpA !== fpB, 'two daemons must have distinct fingerprints');

        var peerDiscovered = waitForEvent(clientA, 'state', function (st) {
            return st && Array.isArray(st.peers) && st.peers.some(function (p) { return p.id === fpB; });
        }, 10000, 'clientA discovering peerB');

        await postRegister(portA, {
            alias: clientB.state.alias || 'Peer B',
            version: '2.2',
            deviceModel: 'BMW iDrive',
            deviceType: 'headless',
            fingerprint: fpB,
            port: portB,
            protocol: 'https',
            download: false
        });
        await peerDiscovered;
        ok('real HTTPS /register populates peer table and emits seq-ordered state event');

        // 3. End-to-end sendFile with respondIncoming({ trust: false })
        var payload1 = crypto.randomBytes(64 * 1024);
        var srcFile1 = path.join(appDataA, 'route.gpx');
        fs.writeFileSync(srcFile1, payload1);

        var pending1P = waitForEvent(clientB, 'state', function (st) {
            return st && st.pendingIncoming && st.pendingIncoming.transferId;
        }, 10000, 'clientB pendingIncoming #1');
        var doneAP1 = waitForEvent(clientA, 'transfer_done', function (ev) {
            return ev && ev.transfer && ev.transfer.direction === 'out';
        }, 15000, 'clientA transfer_done #1');
        var doneBP1 = waitForEvent(clientB, 'transfer_done', function (ev) {
            return ev && ev.transfer && ev.transfer.direction === 'in';
        }, 15000, 'clientB transfer_done #1');

        var sendReply1 = await clientA.sendFile(fpB, srcFile1, { title: 'route.gpx' });
        assert.ok(sendReply1.transferId, 'send_file reply must return transferId');

        var pendState1 = await pending1P;
        await clientB.respondIncoming(pendState1.pendingIncoming.transferId, true, { trust: false });

        var evA1 = await doneAP1;
        var evB1 = await doneBP1;
        assert.strictEqual(evA1.transfer.state, 'done');
        assert.strictEqual(evA1.transfer.transferId, sendReply1.transferId);
        assert.strictEqual(evB1.transfer.state, 'done');
        assert.strictEqual(evB1.files.length, 1);

        var delivered1 = fs.readFileSync(evB1.files[0].path);
        assert.strictEqual(Buffer.compare(delivered1, payload1), 0, 'delivered file #1 bytes must match');
        var trustedAfterOnce = (clientB.state.trusted || []).some(function (t) { return t.fingerprint === fpA; });
        assert.strictEqual(trustedAfterOnce, false, 'trust:false must NOT add sender to trusted list');
        ok('end-to-end sendFile + respondIncoming({ trust: false }) delivers exact bytes without trusting');

        // 4. End-to-end quickSend (C-1 regression) with respondIncoming({ trust: true })
        var payload2 = crypto.randomBytes(32 * 1024);
        var srcFile2 = path.join(appDataA, 'capture.jsonl');
        fs.writeFileSync(srcFile2, payload2);

        var pending2P = waitForEvent(clientB, 'state', function (st) {
            return st && st.pendingIncoming && st.pendingIncoming.transferId;
        }, 10000, 'clientB pendingIncoming #2');
        var doneBP2 = waitForEvent(clientB, 'transfer_done', function (ev) {
            return ev && ev.transfer && ev.transfer.direction === 'in';
        }, 15000, 'clientB transfer_done #2');

        // Keep clientA discovery active while quickSend uses its own short-lived connection
        var quickSendP = ls.quickSend(
            srcFile2,
            { peerId: fpB, title: 'capture.jsonl' },
            { socketPath: sockA, timeoutMs: 15000 }
        );

        var pendState2 = await pending2P;
        await clientB.respondIncoming(pendState2.pendingIncoming.transferId, true, { trust: true });

        var qsRes = await quickSendP;
        var evB2 = await doneBP2;
        assert.strictEqual(qsRes.transfer.state, 'done');
        assert.strictEqual(evB2.transfer.state, 'done');
        assert.strictEqual(evB2.files.length, 1);

        var delivered2 = fs.readFileSync(evB2.files[0].path);
        assert.strictEqual(Buffer.compare(delivered2, payload2), 0, 'delivered file #2 bytes must match');
        var trustedAfterTrust = (clientB.state.trusted || []).some(function (t) { return t.fingerprint === fpA; });
        assert.strictEqual(trustedAfterTrust, true, 'trust:true must persist sender in trusted list');
        ok('end-to-end quickSend waits for transfer_done and respondIncoming({ trust: true }) persists trust');

        // 5. Disconnect cleanup: closing clientA drops its discovery lease cleanly
        clientA.close();
        clientA = null;
        await sleep(200);

        observer = new ls.LocalSendClient({ socketPath: sockA, autoReconnect: false });
        var obsState = await new Promise(function (resolve, reject) {
            var p = waitForEvent(observer, 'state', null, 5000, 'observer state');
            observer.start();
            p.then(resolve, reject);
        });
        assert.strictEqual(obsState.active, false, 'closing last active client must deactivate daemon network');
        assert.strictEqual(obsState.discovering, false);
        ok('disconnecting active client cleans up discovery lease and stops network');

        console.log('test_integration.js: ' + passed + ' passed');
    } catch (err) {
        if (daemonA) console.error('--- daemonA logs ---\n' + daemonA._getLogs());
        if (daemonB) console.error('--- daemonB logs ---\n' + daemonB._getLogs());
        throw err;
    } finally {
        if (clientA) try { clientA.close(); } catch (e) {}
        if (clientB) try { clientB.close(); } catch (e) {}
        if (observer) try { observer.close(); } catch (e) {}
        await stopChild(daemonA);
        await stopChild(daemonB);
        if (builtBin && fs.existsSync(binPath)) {
            try { fs.unlinkSync(binPath); } catch (e) {}
        }
        rmrfSync(tmpRoot);
    }
}

run().catch(function (err) {
    console.error(err);
    process.exit(1);
});
