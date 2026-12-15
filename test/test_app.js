'use strict';
/**
 * Unit tests & end-user UI copy audit for apps/localsend/ui_controller.js.
 */
var assert = require('assert');
var EventEmitter = require('events');
var LocalSendUIController = require('../apps/localsend/ui_controller').LocalSendUIController;

// Forbidden internal / engineering terminology in end-user iDrive UI copy.
var FORBIDDEN_UI_TERMS = [
    /\bnftables\b/i, /\bnft\b/i, /\bwlan_bridge\b/i, /\bmtls\b/i, /\btls\b/i,
    /\b53317\b/, /\bdaemon\b/i, /\bsocket\b/i, /\bso_peercred\b/i,
    /\bv2\.[0-9]\b/i, /\boap\b/i, /\brhmi\b/i, /\bmulticast\b/i,
    /\bfingerprint\b/i, /\bspool\b/i, /\bsystemd\b/i, /\beconnrefused\b/i
];

class MockUI {
    constructor() {
        this.cellsData = Object.create(null);
        this.textData = Object.create(null);
        this.visData = Object.create(null);
        this.clicks = Object.create(null);
        this.visHandlers = [];
        this.openedScreens = [];
    }
    cells(name, row, obj) { this.cellsData[name] = Object.assign({}, obj); }
    text(name, str) { this.textData[name] = str; }
    visible(name, on) { this.visData[name] = !!on; }
    onClick(name, fn) { this.clicks[name] = fn; }
    onVisible(fn) { this.visHandlers.push(fn); }
    open(screen) {
        this.openedScreens.push(screen);
        this.visHandlers.forEach(function (fn) { fn(screen, true); });
    }
    click(name) {
        if (!this.clicks[name]) throw new Error('no click handler for ' + name);
        this.clicks[name]({});
    }
    allRenderedStrings() {
        var out = [];
        var self = this;
        Object.keys(this.cellsData).forEach(function (k) {
            if (self.cellsData[k].Text1stRow) out.push(self.cellsData[k].Text1stRow);
            if (self.cellsData[k].Text2ndRow) out.push(self.cellsData[k].Text2ndRow);
        });
        Object.keys(this.textData).forEach(function (k) {
            if (self.textData[k]) out.push(self.textData[k]);
        });
        return out;
    }
}

class MockClient extends EventEmitter {
    constructor() {
        super();
        this.calls = [];
        this.outbox = [
            { id: 'o1', fileName: 'capture.jsonl', title: 'Highway Capture', size: 420000, sourceApp: 'Hybrid Capture' }
        ];
        this.inbox = [
            { id: 'i1', fileName: 'photo.jpg', size: 2200000, senderAlias: 'Clean Lemon' }
        ];
    }
    _rec(op, args) {
        this.calls.push({ op: op, args: args });
        return Promise.resolve({ ok: true });
    }
    startSharing(sec, mode) { return this._rec('start_sharing', [sec, mode]); }
    stopSharing() { return this._rec('stop_sharing', []); }
    refreshPeers() { return this._rec('refresh_peers', []); }
    respondIncoming(id, acc) { return this._rec('respond_incoming', [id, acc]); }
    cancelTransfer() { return this._rec('cancel_transfer', []); }
    listOutbox() { return Promise.resolve({ ok: true, items: this.outbox }); }
    listInbox() { return Promise.resolve({ ok: true, items: this.inbox }); }
    clearInbox() { this.inbox = []; return this._rec('clear_inbox', []); }
    clearAll(b) { this.inbox = []; this.outbox = []; return this._rec('clear_all', [b]); }
    deleteInbox(id) { this.inbox = this.inbox.filter(function (x) { return x.id !== id; }); return this._rec('delete_inbox', [id]); }
    exportInboxToUsb(id, drv) { return this._rec('export_inbox_usb', [id, drv]); }
    browseUsb(drv, p) { return Promise.resolve({ ok: true, entries: [{ name: 'clip.mp4', relPath: 'clip.mp4', isDir: false, size: 1024000 }] }); }
    sendOutbox(p, f) { return this._rec('send_outbox', [p, f]); }
    sendInbox(p, f) { return this._rec('send_inbox', [p, f]); }
    sendUsb(p, d, r) { return this._rec('send_usb', [p, d, r]); }
    setSettings(patch) { return this._rec('set_settings', [patch]); }
    newRandomName() { return this._rec('new_random_name', []); }
    forgetTrusted(fp) { return this._rec('forget_trusted', [fp]); }
}

function auditCopy(ui, label) {
    var strings = ui.allRenderedStrings();
    for (var i = 0; i < strings.length; i++) {
        for (var j = 0; j < FORBIDDEN_UI_TERMS.length; j++) {
            assert.strictEqual(
                FORBIDDEN_UI_TERMS[j].test(strings[i]),
                false,
                'Forbidden technical term in ' + label + ': ' + JSON.stringify(strings[i])
            );
        }
    }
}

async function flush() {
    await new Promise(function (r) { setImmediate(r); });
}

async function run() {
    var passed = 0;
    function ok(name) { passed += 1; console.log('  PASS:', name); }

    var now = 10000;
    var ui = new MockUI();
    var client = new MockClient();
    var ctrl = new LocalSendUIController({ ui: ui, client: client, nowFn: function () { return now; } });
    ctrl.init();

    // 1. Disconnected initial state
    assert.strictEqual(ui.cellsData.ROW_STATUS.Text1stRow, 'LocalSend is not ready yet');
    auditCopy(ui, 'disconnected');
    ok('disconnected state renders helpful restart guidance');

    // 2. Connected, sharing OFF by default
    client.emit('connected');
    client.emit('state', {
        alias: 'Silver Mango',
        active: false,
        remainingSec: 0,
        autoOffSec: 300,
        autoAcceptTrusted: false,
        peers: [],
        trusted: [{ fingerprint: 'ABC', alias: 'Clean Lemon' }],
        storage: { usedBytes: 2620000, inboxBytes: 2200000, inboxCount: 1, outboxCount: 1, maxSpoolBytes: 209715200 },
        usbDrives: [{ name: 'BMW_USB' }]
    });
    await flush();
    assert.strictEqual(ui.cellsData.ROW_STATUS.Text1stRow, 'Sharing is off');
    assert.strictEqual(ui.cellsData.BTN_TOGGLE.Text1stRow, 'Start Sharing');
    assert.strictEqual(ui.visData.BTN_INCOMING, false);
    assert.strictEqual(ui.visData.BTN_REFRESH, false);
    auditCopy(ui, 'idle-off');
    ok('default connected state has sharing off and hides active-only buttons');

    // 3. Toggle sharing ON -> calls start_sharing with configured 300s window
    ui.click('BTN_TOGGLE');
    await flush();
    assert.strictEqual(client.calls[0].op, 'start_sharing');
    assert.deepStrictEqual(client.calls[0].args, [300, 'window']);

    // 4. Active state + incoming transfer auto-opens INCOMING screen
    client.emit('state', {
        alias: 'Silver Mango',
        active: true,
        remainingSec: 272,
        autoOffSec: 300,
        autoAcceptTrusted: false,
        peers: [{ id: 'p1', alias: 'Clean Lemon', deviceModel: 'iPhone', trusted: true }],
        pendingIncoming: {
            transferId: 'tr1',
            senderAlias: 'Clean Lemon',
            totalFiles: 2,
            totalBytes: 4800000,
            files: [{ fileName: 'trip.json' }, { fileName: 'photo.jpg' }]
        },
        trusted: [{ fingerprint: 'ABC', alias: 'Clean Lemon' }],
        storage: { usedBytes: 2620000, inboxBytes: 2200000, inboxCount: 1, outboxCount: 1, maxSpoolBytes: 209715200 },
        usbDrives: [{ name: 'BMW_USB' }]
    });
    await flush();
    assert.strictEqual(ui.openedScreens[ui.openedScreens.length - 1], 'INCOMING');
    assert.strictEqual(ui.visData.BTN_INCOMING, true);
    auditCopy(ui, 'incoming');

    // Accept transfer
    ui.click('BTN_ACCEPT');
    await flush();
    assert.strictEqual(client.calls[client.calls.length - 1].op, 'respond_incoming');
    assert.deepStrictEqual(client.calls[client.calls.length - 1].args, ['tr1', true]);
    ok('incoming transfer prompt auto-opens and handles Accept');

    // 5. Send Files -> pick outbox item -> opens PEERS -> send to Clean Lemon
    ui.click('TAB_SEND');
    await flush();
    assert.strictEqual(ui.cellsData.SEND_SLOT_0.Text1stRow, 'Highway Capture');
    assert.strictEqual(ui.cellsData.SEND_SLOT_1.Text1stRow, 'USB Drive: BMW_USB');
    auditCopy(ui, 'send');

    ui.click('SEND_SLOT_0');
    await flush();
    assert.strictEqual(ui.openedScreens[ui.openedScreens.length - 1], 'PEERS');
    assert.strictEqual(ui.cellsData.PEER_SLOT_0.Text1stRow, 'Clean Lemon');
    auditCopy(ui, 'peers');

    ui.click('PEER_SLOT_0');
    await flush();
    assert.strictEqual(client.calls[client.calls.length - 1].op, 'send_outbox');
    assert.deepStrictEqual(client.calls[client.calls.length - 1].args, ['p1', 'o1']);
    ok('Send Files -> Choose a Device sends outbox item cleanly');

    // 6. Inbox -> File Action -> Copy to USB + 2x-tap Delete
    ui.click('TAB_INBOX');
    await flush();
    assert.strictEqual(ui.cellsData.INBOX_SLOT_0.Text1stRow, 'photo.jpg');
    auditCopy(ui, 'inbox');

    ui.click('INBOX_SLOT_0');
    await flush();
    assert.strictEqual(ui.openedScreens[ui.openedScreens.length - 1], 'FILE_ACTION');
    ui.click('BTN_COPY_USB');
    await flush();
    assert.strictEqual(client.calls[client.calls.length - 1].op, 'export_inbox_usb');
    auditCopy(ui, 'file_action');

    var callsBeforeDel = client.calls.length;
    ui.click('BTN_DELETE_FILE'); // 1st press arms confirmation
    await flush();
    assert.strictEqual(client.calls.length, callsBeforeDel);
    assert.strictEqual(ui.cellsData.BTN_DELETE_FILE.Text1stRow, 'Press again to delete');
    ui.click('BTN_DELETE_FILE'); // 2nd press deletes
    await flush();
    assert.strictEqual(client.calls[client.calls.length - 1].op, 'delete_inbox');
    ok('Inbox File Actions support USB export and two-tap delete');

    // 7. Settings: random name, timer cycle, auto-accept toggle, copy audit
    ui.click('TAB_SETTINGS');
    await flush();
    assert.strictEqual(ui.cellsData.SET_NAME.Text1stRow, 'Device Name: Silver Mango');
    assert.strictEqual(ui.cellsData.SET_TIMER.Text1stRow, 'Auto-Off Timer: 5 minutes');
    assert.strictEqual(ui.cellsData.SET_APPROVAL.Text1stRow, 'Incoming Transfers: Always Ask');
    auditCopy(ui, 'settings');

    ui.click('SET_NAME');
    await flush();
    assert.strictEqual(client.calls[client.calls.length - 1].op, 'new_random_name');

    ui.click('SET_TIMER');
    await flush();
    assert.deepStrictEqual(client.calls[client.calls.length - 1].args, [{ autoOffSec: 600 }]);

    ui.click('SET_APPROVAL');
    await flush();
    assert.deepStrictEqual(client.calls[client.calls.length - 1].args, [{ autoAcceptTrusted: true }]);
    ok('Settings support random name, timer cycling, approval toggle, and pass end-user copy audit');

    // 8. Vehicle sleep stops active sharing immediately
    ctrl.onVehicleSleep();
    await flush();
    assert.strictEqual(client.calls[client.calls.length - 1].op, 'stop_sharing');
    ok('onVehicleSleep stops active sharing immediately');

    console.log('test_app.js: ' + passed + ' passed');
}

run().catch(function (err) {
    console.error(err);
    process.exit(1);
});
