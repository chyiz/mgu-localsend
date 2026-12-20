'use strict';
/**
 * Unit tests for client/mgu_localsend_client.js (runs cleanly in sandbox with mock stream).
 */
var assert = require('assert');
var fs = require('fs');
var path = require('path');
var EventEmitter = require('events');
var clientLib = require('../client/mgu_localsend_client');

class MockDuplex extends EventEmitter {
    constructor(handler) {
        super();
        this._alreadyConnected = true;
        this._handler = handler;
        this.destroyed = false;
        this.written = [];
    }
    setEncoding() {}
    write(data) {
        if (this.destroyed) throw new Error('stream destroyed');
        this.written.push(data);
        var self = this;
        var lines = String(data).split('\n').filter(Boolean);
        lines.forEach(function (line) {
            var req = JSON.parse(line);
            setImmediate(function () {
                if (self.destroyed) return;
                var resp = self._handler(req, self);
                if (resp) {
                    self.emit('data', JSON.stringify(resp) + '\n');
                }
            });
        });
    }
    pushEvent(ev) {
        if (!this.destroyed) {
            this.emit('data', JSON.stringify(ev) + '\n');
        }
    }
    destroy() {
        if (this.destroyed) return;
        this.destroyed = true;
        this.emit('close');
    }
}

async function run() {
    var passed = 0;
    function ok(name) {
        passed += 1;
        console.log('  PASS:', name);
    }

    // 1. Optional-dependency probe returns false cleanly when socket is absent.
    var absent = await clientLib.isAvailable({ socketPath: '/nonexistent/localsend-missing.sock' });
    assert.strictEqual(absent, false);
    ok('isAvailable returns false when socket missing');

    // 2. probeService & isAvailable validate daemon availability and minimum version.
    var present = await clientLib.isAvailable({
        minVersion: '0.2.4',
        connectFn: function () {
            return new MockDuplex(function (req) {
                if (req.op === 'ping') return { type: 'reply', rid: req.rid, ok: true, version: '0.2.4', state: { active: false } };
                if (req.op === 'state') return { type: 'reply', rid: req.rid, ok: true, state: { active: false } };
                return { type: 'reply', rid: req.rid, ok: false, error: 'unexpected' };
            });
        }
    });
    assert.strictEqual(present, true);
    var oldProbe = await clientLib.probeService({
        minVersion: '0.2.4',
        connectFn: function () {
            return new MockDuplex(function (req) {
                if (req.op === 'ping') return { type: 'reply', rid: req.rid, ok: true, version: '0.2.2', state: { active: false } };
                return { type: 'reply', rid: req.rid, ok: true, state: { active: false } };
            });
        }
    });
    assert.strictEqual(oldProbe.available, true);
    assert.strictEqual(oldProbe.version, '0.2.2');
    assert.strictEqual(oldProbe.compatible, false);
    assert.strictEqual(clientLib.compareSemver('0.2.4', '0.2.3'), 1);
    assert.strictEqual(clientLib.compareSemver('0.2.10', '0.2.4'), 1);
    assert.strictEqual(clientLib.compareSemver('0.2.3', '0.2.4'), -1);
    assert.strictEqual(clientLib.compareSemver('0.2.4', '0.2.4'), 0);
    assert.strictEqual(clientLib.meetsMinVersion('0.2.4', '0.2.4'), true);
    assert.strictEqual(clientLib.meetsMinVersion('0.2.2', '0.2.4'), false);
    ok('probeService, isAvailable, and semver version checks handle compatible and older daemons');

    // 3. quickSend stays connected until matching transfer_done and closes cleanly afterward (C-1).
    var lastStream = null;
    var qs = await clientLib.quickSend('/var/opt/public/oap/oap_12301/data/run.jsonl', { peerId: 'P1', title: 'Run 1' }, {
        connectFn: function () {
            lastStream = new MockDuplex(function (req, stream) {
                if (req.op === 'state') return { type: 'reply', rid: req.rid, ok: true, state: { active: false } };
                if (req.op === 'send_file') {
                    assert.strictEqual(req.peerId, 'P1');
                    assert.strictEqual(req.title, 'Run 1');
                    setTimeout(function () {
                        assert.strictEqual(stream.destroyed, false, 'quickSend must stay connected until transfer_done');
                        stream.pushEvent({
                            type: 'transfer_done',
                            ok: true,
                            transfer: { transferId: 'out_qs1', direction: 'out', state: 'done', filesDone: 1, filesTotal: 1 }
                        });
                    }, 15);
                    return { type: 'reply', rid: req.rid, ok: true, transferId: 'out_qs1' };
                }
                return { type: 'reply', rid: req.rid, ok: false };
            });
            return lastStream;
        }
    });
    assert.strictEqual(qs.ok, true);
    assert.strictEqual(qs.transfer.transferId, 'out_qs1');
    assert.strictEqual(lastStream.destroyed, true);
    ok('quickSend stays connected until matching transfer_done then closes');

    // 3b. quickSendMultiple rejects with errorCode on failed transfer and cancels on timeout.
    var declineErr = null;
    try {
        await clientLib.quickSendMultiple(['/tmp/a.txt', '/tmp/b.txt'], { peerId: 'P1' }, {
            connectFn: function () {
                return new MockDuplex(function (req, stream) {
                    if (req.op === 'state') return { type: 'reply', rid: req.rid, ok: true, state: { active: false } };
                    if (req.op === 'send_multiple_files') {
                        setTimeout(function () {
                            stream.pushEvent({
                                type: 'transfer_done',
                                ok: false,
                                errorCode: 'peer_declined',
                                error: 'Declined on receiving device',
                                transfer: { transferId: 'out_qs2', direction: 'out', state: 'error', errorCode: 'peer_declined' }
                            });
                        }, 10);
                        return { type: 'reply', rid: req.rid, ok: true, transferId: 'out_qs2' };
                    }
                    return { type: 'reply', rid: req.rid, ok: false };
                });
            }
        });
    } catch (err) {
        declineErr = err;
    }
    assert.ok(declineErr && declineErr.code === 'peer_declined', 'expected peer_declined error code');

    var sawCancelOnTimeout = false;
    var timeoutErr = null;
    try {
        await clientLib.quickSend('/tmp/slow.bin', { peerId: 'P1' }, {
            timeoutMs: 60,
            connectFn: function () {
                return new MockDuplex(function (req) {
                    if (req.op === 'state') return { type: 'reply', rid: req.rid, ok: true, state: { active: false } };
                    if (req.op === 'send_file') return { type: 'reply', rid: req.rid, ok: true, transferId: 'out_slow' };
                    if (req.op === 'cancel_transfer') {
                        sawCancelOnTimeout = true;
                        return { type: 'reply', rid: req.rid, ok: true };
                    }
                    return { type: 'reply', rid: req.rid, ok: true };
                });
            }
        });
    } catch (err) {
        timeoutErr = err;
    }
    assert.ok(timeoutErr && timeoutErr.code === 'timeout', 'expected timeout error code');
    assert.strictEqual(sawCancelOnTimeout, true, 'expected cancel_transfer sent on quickSend timeout');
    ok('quickSendMultiple error codes and timeout cancel work cleanly');

    // 4. Persistent LocalSendClient handles discovery/receive leases, status codes (409/403), receive_revoked, and close.
    var mockStream = null;
    var receivedStates = [];
    var transferEvents = [];
    var revokedEvents = [];
    var failNextReceive409 = false;

    var c = new clientLib.LocalSendClient({
        autoReconnect: false,
        connectFn: function () {
            mockStream = new MockDuplex(function (req) {
                if (req.op === 'state') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: 'Silver Mango', active: false, receiving: false, peers: [] } };
                }
                if (req.op === 'start_discovery') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: 'Silver Mango', active: true, discovering: true, receiving: false, peers: [] } };
                }
                if (req.op === 'stop_discovery') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: 'Silver Mango', active: false, discovering: false, receiving: false, peers: [] } };
                }
                if (req.op === 'start_receive') {
                    if (failNextReceive409) {
                        failNextReceive409 = false;
                        return { type: 'reply', rid: req.rid, ok: false, status: 409, error: 'Another transfer is currently in progress' };
                    }
                    assert.strictEqual(req.destSubdir, 'imports');
                    assert.strictEqual(req.appName, 'Cluster Metrics');
                    assert.deepStrictEqual(req.acceptExtensions, ['.json']);
                    return {
                        type: 'reply',
                        rid: req.rid,
                        ok: true,
                        state: { alias: 'Silver Mango', active: true, receiving: true, receiveOwner: 'self', remainingSec: 300, peers: [] }
                    };
                }
                if (req.op === 'stop_receive') {
                    assert.strictEqual(req.ifIdle, true);
                    return {
                        type: 'reply',
                        rid: req.rid,
                        ok: true,
                        state: { alias: 'Silver Mango', active: true, receiving: false, draining: true, receiveOwner: 'self', peers: [] }
                    };
                }
                if (req.op === 'set_alias') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: req.alias, active: true, peers: [] } };
                }
                if (req.op === 'new_random_name') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: 'Calm Cedar', active: true, peers: [] } };
                }
                if (req.op === 'set_auto_accept') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: 'Calm Cedar', autoAcceptTrusted: req.autoAcceptTrusted, peers: [] } };
                }
                if (req.op === 'send_multiple_files') {
                    assert.strictEqual(req.peerId, 'PEER1');
                    assert.strictEqual(req.files.length, 2);
                    assert.strictEqual(req.files[0].path, '/tmp/a.mp4');
                    assert.strictEqual(req.files[0].title, 'Clip1.mp4');
                    assert.strictEqual(req.files[1].path, '/tmp/b.mp4');
                    return { type: 'reply', rid: req.rid, ok: true };
                }
                if (req.op === 'debug_status') {
                    return { type: 'reply', rid: req.rid, ok: false, status: 403, error: 'Diagnostics access is restricted to MGU LocalSend' };
                }
                if (req.op === 'set_debug_log') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { debugLog: !!req.debugLog } };
                }
                if (req.op === 'debug_get_log') {
                    return { type: 'reply', rid: req.rid, ok: true, logText: 'daemon log tail\n' };
                }
                return { type: 'reply', rid: req.rid, ok: true };
            });
            return mockStream;
        }
    });
    c.on('state', function (st) { receivedStates.push(st); });
    c.on('transfer_done', function (ev) { transferEvents.push(ev); });
    c.on('receive_revoked', function (ev) { revokedEvents.push(ev); });

    await new Promise(function (resolve) {
        c.once('connected', resolve);
        c.start();
    });

    var discResp = await c.startDiscovery(180);
    assert.strictEqual(discResp.state.discovering, true);
    await c.stopDiscovery();

    var rcvResp = await c.startReceive({
        durationSec: 300,
        destSubdir: 'imports',
        appName: 'Cluster Metrics',
        acceptExtensions: ['.json']
    });
    assert.strictEqual(rcvResp.state.receiving, true);
    assert.strictEqual(c.state.remainingSec, 300);

    var drainResp = await c.stopReceive({ ifIdle: true });
    assert.strictEqual(drainResp.state.draining, true);

    var aliasResp = await c.setAlias('My M340i');
    assert.strictEqual(aliasResp.state.alias, 'My M340i');

    var nameResp = await c.newRandomName();
    assert.strictEqual(nameResp.state.alias, 'Calm Cedar');

    var autoResp = await c.setAutoAccept(true);
    assert.strictEqual(autoResp.state.autoAcceptTrusted, true);

    var batchResp = await c.sendMultipleFiles('PEER1', [
        { path: '/tmp/a.mp4', title: 'Clip1.mp4', mimeType: 'video/mp4' },
        '/tmp/b.mp4'
    ]);
    assert.strictEqual(batchResp.ok, true);

    mockStream.pushEvent({
        type: 'transfer_done',
        ok: true,
        transfer: { direction: 'in', state: 'done' },
        files: [{ fileName: 'dash.json', path: '/data/imports/dash.json', size: 42 }]
    });
    assert.strictEqual(transferEvents.length, 1);
    assert.strictEqual(transferEvents[0].files[0].fileName, 'dash.json');

    mockStream.pushEvent({ type: 'receive_revoked', ok: true, reason: 'preempted' });
    assert.strictEqual(revokedEvents.length, 1);
    assert.strictEqual(revokedEvents[0].reason, 'preempted');

    // Verify err.status === 409 and err.status === 403 propagation
    failNextReceive409 = true;
    var got409 = 0;
    try {
        await c.startReceive({ destSubdir: 'imports' });
    } catch (err) {
        got409 = err.status;
    }
    assert.strictEqual(got409, 409);

    var got403 = 0;
    try {
        await c.debugStatus();
    } catch (err) {
        got403 = err.status;
    }
    assert.strictEqual(got403, 403);

    var dbgLogSet = await c.setDebugLog(true);
    assert.strictEqual(dbgLogSet.state.debugLog, true);
    var dbgLogGet = await c.getDebugLog();
    assert.strictEqual(dbgLogGet.logText, 'daemon log tail\n');

    c.close();
    assert.strictEqual(mockStream.destroyed, true);
    ok('LocalSendClient discovery/receive leases, 409/403 status codes, receive_revoked, and close');

    // 5. daemon/check.js accepts both idle and active ping replies cleanly.
    var checkMod = require('../daemon/check');
    var idleRes = checkMod.validatePingReply({ ok: true, version: '0.2.3', state: { active: false } });
    assert.strictEqual(idleRes.ok, true);
    assert.ok(/idle/.test(idleRes.message));
    var activeRes = checkMod.validatePingReply({ ok: true, version: '0.2.3', state: { active: true } });
    assert.strictEqual(activeRes.ok, true);
    assert.ok(/active/.test(activeRes.message));
    var badRes = checkMod.validatePingReply({ ok: false, error: 'boom' });
    assert.strictEqual(badRes.ok, false);
    ok('daemon/check.js accepts both idle and active ping states');

    // 6. probeService exposes apiVersion & capabilities and enforces minApi.
    var apiProbeOK = await clientLib.probeService({
        minVersion: '0.2.5',
        minApi: 1,
        connectFn: function () {
            return new MockDuplex(function (req) {
                if (req.op === 'ping') {
                    return { type: 'reply', rid: req.rid, ok: true, version: '0.2.6', apiVersion: 1, capabilities: ['send_multi', 'trust_choice'], state: { seq: 1 } };
                }
                return { type: 'reply', rid: req.rid, ok: true, state: { seq: 1 } };
            });
        }
    });
    assert.strictEqual(apiProbeOK.compatible, true);
    assert.strictEqual(apiProbeOK.apiVersion, 1);
    assert.deepStrictEqual(apiProbeOK.capabilities, ['send_multi', 'trust_choice']);

    var apiProbeTooHigh = await clientLib.probeService({
        minApi: 2,
        connectFn: function () {
            return new MockDuplex(function (req) {
                if (req.op === 'ping') {
                    return { type: 'reply', rid: req.rid, ok: true, version: '0.2.6', apiVersion: 1, state: { seq: 1 } };
                }
                return { type: 'reply', rid: req.rid, ok: true, state: { seq: 1 } };
            });
        }
    });
    assert.strictEqual(apiProbeTooHigh.compatible, false);
    ok('probeService enforces minApi and returns apiVersion & capabilities');

    // 7. Monotonic seq dedup, err.code, respondIncoming trust option, and buffer overflow disconnect.
    var seqStream = null;
    var seqStates = [];
    var trustSent = null;
    var cSeq = new clientLib.LocalSendClient({
        autoReconnect: false,
        connectFn: function () {
            seqStream = new MockDuplex(function (req) {
                if (req.op === 'state') {
                    return { type: 'reply', rid: req.rid, ok: true, seq: 5, state: { seq: 5, alias: 'Seq Five' } };
                }
                if (req.op === 'respond_incoming') {
                    trustSent = req.trust;
                    return { type: 'reply', rid: req.rid, ok: true, seq: 6, state: { seq: 6, alias: 'Seq Six' } };
                }
                return { type: 'reply', rid: req.rid, ok: false, status: 429, code: 'rate_limited', error: 'slow down' };
            });
            return seqStream;
        }
    });
    cSeq.on('state', function (st) { seqStates.push(st.seq); });
    await new Promise(function (resolve) {
        cSeq.once('connected', resolve);
        cSeq.start();
    });
    await cSeq.respondIncoming('tr_1', true, { trust: false });
    assert.strictEqual(trustSent, false);
    // Out-of-order lower seq (4) must be ignored; higher seq (7) must apply.
    seqStream.pushEvent({ type: 'state', ok: true, seq: 4, state: { seq: 4, alias: 'Stale' } });
    assert.strictEqual(cSeq.state.alias, 'Seq Six');
    seqStream.pushEvent({ type: 'state', ok: true, seq: 7, state: { seq: 7, alias: 'Fresh' } });
    assert.strictEqual(cSeq.state.alias, 'Fresh');

    var gotCode = '';
    try {
        await cSeq.request('set_alias', { alias: 'X' });
    } catch (e) {
        gotCode = e.code;
    }
    assert.strictEqual(gotCode, 'rate_limited');

    // Oversized line without newline must destroy socket with lastError === 'protocol_error'.
    var protoErrSeen = null;
    cSeq.on('socketError', function (err) { protoErrSeen = err; });
    seqStream.emit('data', 'x'.repeat(600 * 1024));
    assert.strictEqual(seqStream.destroyed, true);
    assert.strictEqual(cSeq.lastError, 'protocol_error');
    assert.ok(protoErrSeen && protoErrSeen.code === 'protocol_error');
    cSeq.close();
    ok('seq dedup, err.code, respondIncoming trust option, and buffer overflow disconnect work');

    // 8. Sync guard: client/mgu_localsend_client.js and apps/localsend/mgu_localsend_client.js stay byte-identical.
    var canonicalClient = fs.readFileSync(path.join(__dirname, '..', 'client', 'mgu_localsend_client.js'));
    var appCopyClient = fs.readFileSync(path.join(__dirname, '..', 'apps', 'localsend', 'mgu_localsend_client.js'));
    assert.strictEqual(Buffer.compare(canonicalClient, appCopyClient), 0, 'apps/localsend/mgu_localsend_client.js drifted from client/mgu_localsend_client.js');
    ok('client/mgu_localsend_client.js and apps/localsend copy are byte-identical');

    console.log('test_client.js: ' + passed + ' passed');
}

run().catch(function (err) {
    console.error(err);
    process.exit(1);
});
