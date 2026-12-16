'use strict';
/**
 * Unit tests for client/mgu_localsend_client.js (runs cleanly in sandbox with mock stream).
 */
var assert = require('assert');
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

    // 2. isAvailable returns true when daemon answers ping.
    var present = await clientLib.isAvailable({
        connectFn: function () {
            return new MockDuplex(function (req) {
                if (req.op === 'ping') return { type: 'reply', rid: req.rid, ok: true, version: '0.1.0', state: { active: false } };
                if (req.op === 'state') return { type: 'reply', rid: req.rid, ok: true, state: { active: false } };
                return { type: 'reply', rid: req.rid, ok: false, error: 'unexpected' };
            });
        }
    });
    assert.strictEqual(present, true);
    ok('isAvailable returns true when ping succeeds');

    // 3. Offline enqueueOutbox closes transient socket immediately after reply.
    var lastStream = null;
    var enq = await clientLib.enqueueOutbox('/var/opt/public/oap/oap_12301/data/run.jsonl', { title: 'Run 1' }, {
        connectFn: function () {
            lastStream = new MockDuplex(function (req) {
                if (req.op === 'state') return { type: 'reply', rid: req.rid, ok: true, state: { active: false } };
                if (req.op === 'enqueue_outbox') {
                    assert.strictEqual(req.title, 'Run 1');
                    return { type: 'reply', rid: req.rid, ok: true, item: { id: 'abc', fileName: 'run.jsonl' } };
                }
                return { type: 'reply', rid: req.rid, ok: false };
            });
            return lastStream;
        }
    });
    assert.strictEqual(enq.item.id, 'abc');
    assert.strictEqual(lastStream.destroyed, true);
    ok('enqueueOutbox sends request and closes transient connection');

    // 4. Persistent LocalSendClient handles state pushes, RPCs, errors, and clean close.
    var mockStream = null;
    var receivedStates = [];
    var transferEvents = [];
    var c = new clientLib.LocalSendClient({
        autoReconnect: false,
        connectFn: function () {
            mockStream = new MockDuplex(function (req) {
                if (req.op === 'state') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: 'Silver Mango', active: false, peers: [] } };
                }
                if (req.op === 'start_sharing') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: 'Silver Mango', active: true, remainingSec: 300, peers: [] } };
                }
                if (req.op === 'new_random_name') {
                    return { type: 'reply', rid: req.rid, ok: true, state: { alias: 'Calm Cedar', active: true, remainingSec: 299, peers: [] } };
                }
                if (req.op === 'delete_inbox') {
                    return { type: 'reply', rid: req.rid, ok: false, error: 'file not found' };
                }
                if (req.op === 'send_multiple_files') {
                    assert.strictEqual(req.peerId, 'PEER1');
                    assert.strictEqual(req.files.length, 2);
                    assert.strictEqual(req.files[0].path, '/tmp/a.mp4');
                    assert.strictEqual(req.files[0].title, 'Clip1.mp4');
                    assert.strictEqual(req.files[1].path, '/tmp/b.mp4');
                    return { type: 'reply', rid: req.rid, ok: true };
                }
                return { type: 'reply', rid: req.rid, ok: true };
            });
            return mockStream;
        }
    });
    c.on('state', function (st) { receivedStates.push(st); });
    c.on('transfer_done', function (ev) { transferEvents.push(ev); });

    await new Promise(function (resolve) {
        c.once('connected', resolve);
        c.start();
    });

    var startResp = await c.startSharing(300);
    assert.strictEqual(startResp.state.active, true);
    assert.strictEqual(c.state.remainingSec, 300);

    var nameResp = await c.newRandomName();
    assert.strictEqual(nameResp.state.alias, 'Calm Cedar');

    var batchResp = await c.sendMultipleFiles('PEER1', [
        { path: '/tmp/a.mp4', title: 'Clip1.mp4', mimeType: 'video/mp4' },
        '/tmp/b.mp4'
    ]);
    assert.strictEqual(batchResp.ok, true);

    mockStream.pushEvent({ type: 'transfer_done', ok: true, transfer: { direction: 'in', state: 'done' } });
    assert.strictEqual(transferEvents.length, 1);

    var rejected = false;
    try {
        await c.deleteInbox('missing');
    } catch (err) {
        rejected = /file not found/.test(err.message);
    }
    assert.strictEqual(rejected, true);

    c.close();
    assert.strictEqual(mockStream.destroyed, true);
    ok('LocalSendClient RPCs, state updates, push events, error handling, and close');

    // 5. daemon/check.js accepts both idle and active ping replies cleanly.
    var checkMod = require('../daemon/check');
    var idleRes = checkMod.validatePingReply({ ok: true, version: '0.2.0', state: { active: false } });
    assert.strictEqual(idleRes.ok, true);
    assert.ok(/idle/.test(idleRes.message));
    var activeRes = checkMod.validatePingReply({ ok: true, version: '0.2.0', state: { active: true } });
    assert.strictEqual(activeRes.ok, true);
    assert.ok(/active/.test(activeRes.message));
    var badRes = checkMod.validatePingReply({ ok: false, error: 'boom' });
    assert.strictEqual(badRes.ok, false);
    ok('daemon/check.js accepts both idle and active ping states');

    console.log('test_client.js: ' + passed + ' passed');
}

run().catch(function (err) {
    console.error(err);
    process.exit(1);
});
