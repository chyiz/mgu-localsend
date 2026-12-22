'use strict';
/**
 * Unit & UX tests for MGU LocalSend (direct per-app receive folder, direct USB read/export,
 * preemption & background continuation, Session Diagnostics, and End-User-First UI copy).
 */
var assert = require('assert');
var EventEmitter = require('events');
var fs = require('fs');
var os = require('os');
var path = require('path');
var LocalSendUIController = require('../apps/localsend/ui_controller').LocalSendUIController;
var mkdirpSync = require('../apps/localsend/local_files').mkdirpSync;
var KIT_DIR = path.resolve(process.env.MGU_KIT_DIR || path.join(__dirname, '..', 'vendor', 'mgu-kit'));
var createToolbarIconSetter = require(path.join(KIT_DIR, 'runtime', 'toolbar_icon')).createToolbarIconSetter;

function flushMicrotasks() {
    return new Promise(function (resolve) { setImmediate(resolve); });
}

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

function createMockUI() {
    var handlers = {};
    var visHandlers = [];
    var texts = {};
    var rows = {};
    var vis = {};
    var tbIcons = {
        TB_RECEIVE: 'tab_receive_active.png',
        TB_SEND: 'tab_send.png',
        TB_SETTINGS: 'tab_settings.png'
    };
    var openScreens = { MAIN: true };
    var opened = [];
    var closed = [];

    return {
        handlers: handlers,
        texts: texts,
        rows: rows,
        vis: vis,
        tbIcons: tbIcons,
        opened: opened,
        closed: closed,
        onClick: function (name, fn) { handlers[name] = fn; },
        onVisible: function (fn) { visHandlers.push(fn); },
        text: function (name, val) { texts[name] = String(val); return Promise.resolve(); },
        cells: function (name, row, obj) {
            rows[name] = Object.assign({}, rows[name] || {}, obj);
            return Promise.resolve();
        },
        visible: function (name, on) { vis[name] = !!on; return Promise.resolve(); },
        toolbarIcon: function (name, icon) { tbIcons[name] = icon; return Promise.resolve(); },
        open: function (name) {
            openScreens[name] = true;
            opened.push(name);
            visHandlers.forEach(function (fn) { fn(name, true); });
            return Promise.resolve();
        },
        close: function (name) {
            openScreens[name] = false;
            closed.push(name);
            visHandlers.forEach(function (fn) { fn(name, false); });
            return Promise.resolve();
        },
        setScreenVisible: function (name, on) {
            openScreens[name] = !!on;
            visHandlers.forEach(function (fn) { fn(name, !!on); });
        },
        isVisible: function (name) { return !!openScreens[name]; },
        click: function (name) {
            if (!handlers[name]) throw new Error('no click handler for ' + name);
            return Promise.resolve(handlers[name]({}));
        }
    };
}

function createMockSettings() {
    var store = { autoOffSec: 300 };
    return {
        store: store,
        get: function (k) { return store[k]; },
        set: function (k, v) { store[k] = v; }
    };
}

class MockClient extends EventEmitter {
    constructor() {
        super();
        this.calls = [];
        this.debugCalls = 0;
        this.state = {
            apiVersion: 1,
            version: '0.3.0',
            protocolVersion: '2.2',
            alias: 'Happy Apple',
            fingerprint: 'AABBCC',
            active: false,
            discovering: false,
            receiving: false,
            draining: false,
            receiveOwner: 'none',
            busy: false,
            remainingSec: 0,
            autoAcceptTrusted: false,
            debugLog: false,
            peers: [],
            trusted: [{ fingerprint: 'PEER1', alias: 'Clean Lemon', deviceModel: 'iPhone' }]
        };
        this.debugSnapshot = {
            sharingActive: true,
            debugLog: false,
            localIp: '172.16.222.100',
            port: 53317,
            peerCount: 1,
            discoveryLeaseCount: 1,
            receiveLease: {
                ownerApp: 'cluster_metrics',
                ownerUid: 12301,
                appName: 'Cluster Metrics',
                state: 'idle',
                remainingSec: 245,
                destSubdir: 'imports'
            },
            activeTransfer: {
                ownerApp: 'dashcam_sender',
                direction: 'out',
                state: 'transferring',
                peerAlias: 'Clean Lemon',
                filesDone: 1,
                filesTotal: 3,
                percent: 62
            },
            connectedClients: [
                { appId: 'cluster_metrics', uid: 12301, pid: 501, discoveryLeases: 0, ownsReceive: true },
                { appId: 'dashcam_sender', uid: 12302, pid: 502, discoveryLeases: 1, ownsReceive: false },
                { appId: 'localsend', uid: 12305, pid: 505, discoveryLeases: 0, ownsReceive: false }
            ]
        };
    }
    pushState(patch) {
        this.state = Object.assign({}, this.state, patch || {});
        this.emit('state', this.state);
    }
    startDiscovery(dur) {
        this.calls.push(['startDiscovery', dur]);
        this.pushState({
            active: true,
            discovering: true,
            peers: [{ id: 'PEER1', alias: 'Clean Lemon', deviceModel: 'iPhone', deviceType: 'mobile', protocol: 'https', trusted: true }]
        });
        return Promise.resolve({ ok: true, state: this.state });
    }
    stopDiscovery() {
        this.calls.push(['stopDiscovery']);
        var stillActive = !!(this.state.receiving || this.state.draining);
        this.pushState({
            active: stillActive,
            discovering: false,
            peers: stillActive ? this.state.peers : []
        });
        return Promise.resolve({ ok: true, state: this.state });
    }
    startReceive(opts) {
        this.calls.push(['startReceive', opts]);
        if (this.state.busy) {
            var err = new Error('Another transfer is currently in progress');
            err.status = 409;
            err.code = 'busy';
            return Promise.reject(err);
        }
        this.pushState({
            active: true,
            receiving: true,
            draining: false,
            receiveOwner: 'self',
            remainingSec: (opts && opts.durationSec) || 300,
            peers: [{ id: 'PEER1', alias: 'Clean Lemon', deviceModel: 'iPhone', deviceType: 'mobile', protocol: 'https', trusted: true }]
        });
        return Promise.resolve({ ok: true, state: this.state });
    }
    stopReceive(opts) {
        var ifIdle = !!(opts && opts.ifIdle);
        this.calls.push(['stopReceive', ifIdle]);
        var hasIn = !!(this.state.activeTransfer && this.state.activeTransfer.direction === 'in');
        if (ifIdle && hasIn) {
            this.pushState({
                receiving: false,
                draining: true,
                remainingSec: 0
            });
            return Promise.resolve({ ok: true, state: this.state });
        }
        var stillActive = !!this.state.discovering;
        this.pushState({
            active: stillActive,
            receiving: false,
            draining: false,
            receiveOwner: 'none',
            remainingSec: 0,
            activeTransfer: null
        });
        return Promise.resolve({ ok: true, state: this.state });
    }
    refreshPeers() {
        this.calls.push(['refreshPeers']);
        this.emit('state', this.state);
        return Promise.resolve({ ok: true, state: this.state });
    }
    respondIncoming(id, accept, opts) {
        this.calls.push(['respondIncoming', id, accept, opts]);
        this.pushState({ pendingIncoming: null });
        return Promise.resolve({ ok: true, state: this.state });
    }
    cancelTransfer() {
        this.calls.push(['cancelTransfer']);
        this.pushState({ activeTransfer: null });
        return Promise.resolve({ ok: true, state: this.state });
    }
    sendFile(peerId, filePath, meta) {
        this.calls.push(['sendFile', peerId, filePath, meta]);
        this.emit('state', this.state);
        return Promise.resolve({ ok: true, state: this.state });
    }
    newRandomName() {
        this.calls.push(['newRandomName']);
        this.pushState({ alias: 'Silver Mango' });
        return Promise.resolve({ ok: true, state: this.state });
    }
    setAutoAccept(enabled) {
        this.calls.push(['setAutoAccept', enabled]);
        this.pushState({ autoAcceptTrusted: !!enabled });
        return Promise.resolve({ ok: true, state: this.state });
    }
    forgetTrusted(fp) {
        this.calls.push(['forgetTrusted', fp]);
        this.pushState({
            trusted: this.state.trusted.filter(function (t) { return t.fingerprint !== fp; })
        });
        return Promise.resolve({ ok: true, state: this.state });
    }
    debugStatus() {
        this.debugCalls += 1;
        this.calls.push(['debugStatus']);
        return Promise.resolve({ ok: true, debug: this.debugSnapshot });
    }
    debugForceReset() {
        this.debugCalls += 1;
        this.calls.push(['debugForceReset']);
        this.debugSnapshot = {
            sharingActive: false,
            debugLog: !!this.state.debugLog,
            port: 53317,
            peerCount: 0,
            discoveryLeaseCount: 0,
            receiveLease: null,
            activeTransfer: null,
            connectedClients: [{ appId: 'localsend', uid: 12305, pid: 505, discoveryLeases: 0, ownsReceive: false }]
        };
        this.pushState({
            active: false,
            discovering: false,
            receiving: false,
            draining: false,
            receiveOwner: 'none',
            busy: false,
            remainingSec: 0,
            activeTransfer: null
        });
        return Promise.resolve({ ok: true, debug: this.debugSnapshot, state: this.state });
    }
    setDebugLog(enabled) {
        this.calls.push(['setDebugLog', !!enabled]);
        this.debugSnapshot = Object.assign({}, this.debugSnapshot, { debugLog: !!enabled });
        this.pushState({ debugLog: !!enabled });
        return Promise.resolve({ ok: true, debug: this.debugSnapshot, state: this.state });
    }
    getDebugLog() {
        this.calls.push(['getDebugLog']);
        return Promise.resolve({ ok: true, logText: '2026-12-18T14:00:00Z INFO daemon test line\n' });
    }
}

async function run() {
    var passed = 0;
    function ok(name) {
        passed += 1;
        console.log('  PASS:', name);
    }

    var sandboxRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'mgu-localsend-app-test-'));
    var dataDir = path.join(sandboxRoot, 'data');
    var usbRoot = path.join(sandboxRoot, 'media');
    try {
        // Seed USB drive tree and one pre-existing received file on disk
        mkdirpSync(path.join(dataDir, 'received'));
        fs.writeFileSync(path.join(dataDir, 'received', 'dash_photo.jpg'), Buffer.alloc(2048, 0x42));
        mkdirpSync(path.join(usbRoot, 'BMW_USB', 'Routes'));
        fs.writeFileSync(path.join(usbRoot, 'BMW_USB', 'map_backup.gpx'), '<gpx>root</gpx>');
        fs.writeFileSync(path.join(usbRoot, 'BMW_USB', 'Routes', 'alps.gpx'), '<gpx>alps</gpx>');

        var ui = createMockUI();
        var client = new MockClient();
        var settings = createMockSettings();
        var ctrl = new LocalSendUIController({
            ui: ui,
            client: client,
            settings: settings,
            dataDir: dataDir,
            usbRoot: usbRoot,
            version: '0.2.3'
        });
        ctrl.init();

        // 1. Disconnected state renders clean status and fixed 3-button toolbar
        await flushMicrotasks();
        assert.strictEqual(ui.texts.RCV_STATUS, 'Service unavailable');
        assert.strictEqual(ui.tbIcons.TB_RECEIVE, 'tab_receive_active.png');
        assert.strictEqual(ui.tbIcons.TB_SEND, 'tab_send.png');
        assert.strictEqual(ui.tbIcons.TB_SETTINGS, 'tab_settings.png');
        ok('disconnected state renders helpful guidance with Receive toolbar active');

        // 2. Connected default state: Receive Offline by default, Start Receiving acquires per-app Receive Lease
        client.pushState();
        assert.ok(/Offline/.test(ui.texts.RCV_STATUS));
        assert.ok(/Happy Apple/.test(ui.texts.RCV_STATUS));
        assert.strictEqual(ui.rows.BTN_TOGGLE_RCV.Text1stRow, 'Start Receiving');
        assert.ok(/1 file/.test(ui.rows.BTN_RECEIVED_FILES.Text2ndRow));

        await ui.click('BTN_TOGGLE_RCV');
        var lastCall = client.calls[client.calls.length - 1];
        assert.strictEqual(lastCall[0], 'startReceive');
        assert.deepStrictEqual(lastCall[1], { durationSec: 300, destSubdir: 'received', appName: 'LocalSend' });
        assert.strictEqual(ui.rows.BTN_TOGGLE_RCV.Text1stRow, 'Stop Receiving');
        assert.ok(/Discoverable \(5:00 left\)/.test(ui.texts.RCV_STATUS));
        // Countdown ticks down locally on 1-second renders without waiting for daemon pushes
        ctrl.receiveExpiresAtMs -= 5000;
        ctrl.render();
        assert.ok(/Discoverable \(4:55 left\)/.test(ui.texts.RCV_STATUS));
        ok('Receive starts Offline, toggles Start Receiving, and ticks countdown locally every second');

        // 3. Incoming transfer opens 3-button INCOMING_POPUP -> Accept Once / Accept & Trust / Decline
        client.pushState({
            pendingIncoming: {
                transferId: 'tr_99',
                senderAlias: 'Clean Lemon',
                totalFiles: 1,
                totalBytes: 4096,
                files: [{ fileName: 'trip_route.gpx' }]
            }
        });
        await flushMicrotasks();
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'INCOMING_POPUP');
        assert.ok(/Clean Lemon/.test(ui.texts.POP_BODY));
        assert.ok(/trip_route\.gpx/.test(ui.texts.POP_BODY));
        assert.strictEqual(ui.texts.BTN_POP_ACCEPT_ONCE, 'Accept Once');
        assert.strictEqual(ui.texts.BTN_POP_ACCEPT_TRUST, 'Accept & Trust');
        assert.strictEqual(ui.texts.BTN_POP_DECLINE, 'Decline');
        await ui.click('BTN_POP_ACCEPT_ONCE');
        assert.deepStrictEqual(client.calls[client.calls.length - 1], ['respondIncoming', 'tr_99', true, { trust: false }]);
        assert.strictEqual(ui.closed[ui.closed.length - 1], 'INCOMING_POPUP');

        // Accept & Trust sends trust: true
        client.pushState({
            pendingIncoming: {
                transferId: 'tr_100',
                senderAlias: 'Clean Lemon',
                totalFiles: 1,
                totalBytes: 1024,
                files: [{ fileName: 'notes.txt' }]
            }
        });
        await flushMicrotasks();
        await ui.click('BTN_POP_ACCEPT_TRUST');
        assert.deepStrictEqual(client.calls[client.calls.length - 1], ['respondIncoming', 'tr_100', true, { trust: true }]);

        // Decline sends accept: false
        client.pushState({
            pendingIncoming: {
                transferId: 'tr_101',
                senderAlias: 'Unknown Phone',
                totalFiles: 1,
                totalBytes: 512,
                files: [{ fileName: 'spam.bin' }]
            }
        });
        await flushMicrotasks();
        await ui.click('BTN_POP_DECLINE');
        assert.deepStrictEqual(client.calls[client.calls.length - 1], ['respondIncoming', 'tr_101', false, undefined]);
        assert.ok(/declined/i.test(ui.texts.RCV_HINT));

        // Simulate daemon delivering file directly into <dataDir>/received/trip_route.gpx
        var deliveredPath = path.join(dataDir, 'received', 'trip_route.gpx');
        fs.writeFileSync(deliveredPath, '<gpx>delivered-direct</gpx>');
        client.emit('transfer_done', {
            ok: true,
            transfer: { direction: 'in', state: 'done', currentFile: 'trip_route.gpx', filesDone: 1 },
            files: [{
                fileName: 'trip_route.gpx',
                path: deliveredPath,
                size: 27,
                senderAlias: 'Clean Lemon',
                createdAt: Date.now() + 1000
            }]
        });
        await flushMicrotasks();
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'STATUS_POPUP');
        assert.strictEqual(ui.texts.ST_POP_TITLE, 'File Received');
        assert.ok(/Saved trip_route\.gpx/.test(ui.texts.ST_POP_BODY));
        await ui.click('BTN_ST_POP_OK');

        // Partial batch inbound transfer records delivered files and reports partial status cleanly
        client.emit('transfer_done', {
            ok: false,
            errorCode: 'partial',
            transfer: { direction: 'in', state: 'partial', filesDone: 1, filesTotal: 2, errorCode: 'partial' },
            files: [{
                fileName: 'trip_route.gpx',
                path: deliveredPath,
                size: 27,
                senderAlias: 'Clean Lemon',
                createdAt: Date.now() + 1000
            }]
        });
        await flushMicrotasks();
        assert.strictEqual(ui.texts.ST_POP_TITLE, 'Transfer Partially Complete');
        assert.ok(/Saved 1 of 2 files/.test(ui.texts.ST_POP_BODY));
        await ui.click('BTN_ST_POP_OK');
        ok('incoming 3-button popup, direct delivery, and partial batch status work cleanly');

        // 4. Received Files & File Details use direct Node fs (USB export with deduplication, 2-tap delete, Send handoff)
        await ui.click('BTN_RECEIVED_FILES');
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'RECEIVED_FILES');
        assert.strictEqual(ui.rows.INBOX_SLOT_0.Text1stRow, 'trip_route.gpx');
        assert.ok(/From Clean Lemon/.test(ui.rows.INBOX_SLOT_0.Text2ndRow));

        await ui.click('INBOX_SLOT_0');
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'FILE_DETAILS');
        assert.strictEqual(ui.texts.DET_NAME, 'trip_route.gpx');

        // Direct USB copy twice verifies collision deduplication on USB stick!
        await ui.click('BTN_DET_USB');
        assert.strictEqual(fs.readFileSync(path.join(usbRoot, 'BMW_USB', 'LocalSend', 'trip_route.gpx'), 'utf8'), '<gpx>delivered-direct</gpx>');
        assert.ok(/BMW_USB\/LocalSend\/trip_route\.gpx/.test(ui.texts.DET_STATUS));
        await ui.click('BTN_ST_POP_OK');
        await ui.click('BTN_DET_USB');
        assert.strictEqual(fs.existsSync(path.join(usbRoot, 'BMW_USB', 'LocalSend', 'trip_route (1).gpx')), true);
        await ui.click('BTN_ST_POP_OK');

        // First tap on Delete arms confirmation without removing file
        await ui.click('BTN_DET_DELETE');
        assert.strictEqual(ui.rows.BTN_DET_DELETE.Text1stRow, 'Confirm Delete File');
        assert.strictEqual(fs.existsSync(deliveredPath), true);

        // Send to Device pre-selects received file and switches to Send tab
        await ui.click('BTN_DET_SEND');
        await flushMicrotasks();
        assert.strictEqual(ctrl.activeTab, 'send');
        assert.ok(/Selected: trip_route\.gpx/.test(ui.texts.SND_SELECTED));
        ok('Received Files & File Details manage local files and USB copies directly via Node fs');

        // 5. Send tab: send received file & browse USB folders directly via Node fs -> sendFile
        var opensBeforeSend = ui.opened.length;
        await ui.click('SND_PEER_0');
        lastCall = client.calls[client.calls.length - 1];
        assert.strictEqual(lastCall[0], 'sendFile');
        assert.strictEqual(lastCall[1], 'PEER1');
        assert.strictEqual(lastCall[2], deliveredPath);
        assert.deepStrictEqual(lastCall[3], { title: 'trip_route.gpx' });

        client.emit('transfer_done', {
            transfer: { direction: 'out', state: 'done', currentFile: 'trip_route.gpx', peerAlias: 'Clean Lemon', filesDone: 1, filesTotal: 1 }
        });
        await flushMicrotasks();
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'STATUS_POPUP');
        assert.strictEqual(ui.texts.ST_POP_TITLE, 'File Sent');
        assert.ok(ui.opened.length > opensBeforeSend);
        await ui.click('BTN_ST_POP_OK');

        // Foreign outbound transfer_done must be ignored defensively
        var opensBeforeForeign = ui.opened.length;
        client.emit('transfer_done', {
            transfer: { direction: 'out', state: 'done', currentFile: 'DriveRecorder_clip.mp4', peerAlias: 'Clean Lemon', filesDone: 1, filesTotal: 1 }
        });
        await flushMicrotasks();
        assert.strictEqual(ui.opened.length, opensBeforeForeign);

        // Browse USB Drive directly via Node fs -> sees exported LocalSend folder + Routes -> enter Routes -> pick alps.gpx -> sendFile
        await ui.click('BTN_PICK_USB');
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'PICK_USB_FILES');
        assert.strictEqual(ui.rows.PUSB_SLOT_0.Text1stRow, '[Folder] LocalSend');
        assert.strictEqual(ui.rows.PUSB_SLOT_1.Text1stRow, '[Folder] Routes');
        await ui.click('PUSB_SLOT_1');
        assert.strictEqual(ui.rows.PUSB_SLOT_0.Text1stRow, 'alps.gpx');
        assert.strictEqual(ui.vis.PUSB_UP, true);
        await ui.click('PUSB_SLOT_0');
        assert.strictEqual(ui.closed[ui.closed.length - 1], 'PICK_USB_FILES');
        assert.ok(/alps\.gpx/.test(ui.texts.SND_SELECTED));
        await ui.click('SND_PEER_0');
        lastCall = client.calls[client.calls.length - 1];
        assert.strictEqual(lastCall[0], 'sendFile');
        assert.strictEqual(lastCall[1], 'PEER1');
        assert.ok(/BMW_USB\/Routes\/alps\.gpx$/.test(lastCall[2]));
        ctrl.ownOutboundSend = false;
        ok('Send tab browses USB folders via Node fs and dispatches sendFile');

        // 6. Discovery lifecycle, preemption (receive_revoked), busy lockout, and background continuation (ifIdle: true)
        await ui.click('TB_RECEIVE');
        // Leaving Send tab stops discovery WITHOUT stopping our active Receive lease!
        assert.deepStrictEqual(client.calls[client.calls.length - 1], ['stopDiscovery']);
        assert.strictEqual(client.state.receiving, true);

        // Preemption by another app emits receive_revoked -> switches Receive UI cleanly to Offline
        client.state.receiving = false;
        client.state.receiveOwner = 'other';
        client.emit('receive_revoked', { reason: 'preempted' });
        assert.ok(/Offline/.test(ui.texts.RCV_STATUS));
        assert.ok(/switched to another app/.test(ui.texts.RCV_HINT));

        // Busy state from another app's active transfer blocks Start Receiving cleanly
        client.pushState({ busy: true, receiveOwner: 'other' });
        assert.ok(/Busy/.test(ui.texts.RCV_STATUS));
        await ui.click('BTN_TOGGLE_RCV');
        assert.ok(/in progress/.test(ui.texts.RCV_HINT));

        // Clear busy -> acquire Receive -> start inbound transfer -> background app (switch to Navigation) -> stopReceive(ifIdle: true) drains!
        client.pushState({ busy: false, receiveOwner: 'none' });
        await ui.click('BTN_TOGGLE_RCV');
        assert.strictEqual(client.state.receiving, true);
        client.pushState({
            activeTransfer: { direction: 'in', state: 'transferring', currentFile: 'large_map.zip', peerAlias: 'Clean Lemon', percent: 45 }
        });
        ui.setScreenVisible('MAIN', false);
        await ctrl.onAppBackgrounded();
        assert.deepStrictEqual(client.calls[client.calls.length - 1], ['stopReceive', true]);
        assert.strictEqual(client.state.draining, true);
        ui.setScreenVisible('MAIN', true);
        ctrl.render();
        assert.ok(/Finishing transfer/.test(ui.texts.RCV_STATUS));
        await ui.click('BTN_TOGGLE_RCV'); // explicit Stop cancels immediately with ifIdle: false
        assert.deepStrictEqual(client.calls[client.calls.length - 1], ['stopReceive', false]);
        ok('discovery/receive separation, preemption, busy state, and background draining work cleanly');

        // Verify normal Receive & Send flows used ZERO special debug RPCs!
        assert.strictEqual(client.debugCalls, 0, 'normal Receive/Send flows must never call debugStatus or debugForceReset');
        ok('normal Receive and Send flows use zero special/debug RPCs');

        // 7. Settings tab + Session Diagnostics + About
        await ui.click('TB_SETTINGS');
        assert.strictEqual(ui.tbIcons.TB_RECEIVE, 'tab_receive.png');
        assert.strictEqual(ui.tbIcons.TB_SEND, 'tab_send.png');
        assert.strictEqual(ui.tbIcons.TB_SETTINGS, 'tab_settings_active.png');
        assert.strictEqual(Object.keys(ui.vis).some(function (k) { return k.indexOf('TB_') === 0; }), false);

        await ui.click('SET_NAME');
        assert.ok(/Silver Mango/.test(ui.rows.SET_NAME.Text2ndRow));
        await ui.click('SET_TIMER');
        assert.strictEqual(settings.get('autoOffSec'), 600);
        assert.ok(/10 minutes/.test(ui.rows.SET_TIMER.Text2ndRow));
        await ui.click('SET_AUTO_ACCEPT');
        assert.strictEqual(client.state.autoAcceptTrusted, true);

        await ui.click('SET_TRUSTED');
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'TRUSTED_DEVICES');
        await ui.click('TR_SLOT_0');
        assert.ok(/Confirm Remove/.test(ui.rows.TR_SLOT_0.Text1stRow));
        await ui.click('TR_SLOT_0');
        assert.deepStrictEqual(client.calls[client.calls.length - 1], ['forgetTrusted', 'PEER1']);
        await ui.close('TRUSTED_DEVICES');

        // 2-tap Clear Received Files Storage removes files from <dataDir>/received/
        await ui.click('SET_STORAGE');
        assert.ok(/Confirm Clear/.test(ui.rows.SET_STORAGE.Text1stRow));
        await ui.click('SET_STORAGE');
        assert.strictEqual(ctrl.inboxItems.length, 0);
        await ui.click('BTN_ST_POP_OK');

        // Session Diagnostics screen inspects active session holders and performs 2-tap Reset Active Session
        await ui.click('SET_DIAG');
        await flushMicrotasks();
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'DIAGNOSTICS');
        assert.strictEqual(client.debugCalls, 1);
        assert.ok(/Cluster Metrics/.test(ui.texts.DIAG_SUMMARY));
        assert.ok(/dashcam_sender/.test(ui.texts.DIAG_SUMMARY));
        await ui.click('BTN_DIAG_RESET'); // first tap arms confirm
        assert.strictEqual(ui.rows.BTN_DIAG_RESET.Text1stRow, 'Confirm Reset Active Session');
        assert.strictEqual(client.debugCalls, 1);
        await ui.click('BTN_DIAG_RESET'); // second tap resets
        assert.strictEqual(client.debugCalls, 2);
        assert.ok(/Idle/.test(ui.texts.DIAG_SUMMARY));
        assert.ok(/reset/.test(ui.texts.DIAG_NOTICE));
        await ui.close('DIAGNOSTICS');

        await ui.click('SET_ABOUT');
        assert.strictEqual(ui.opened[ui.opened.length - 1], 'ABOUT');
        assert.ok(/Version 0\.2\.3/.test(ui.texts.ABT_BODY));
        assert.ok(/LocalSend Protocol: v2\.2/.test(ui.texts.ABT_BODY));
        assert.ok(/localgo/.test(ui.texts.ABT_BODY));
        assert.ok(/MIT License/.test(ui.texts.ABT_BODY));
        await ui.close('ABOUT');
        ok('Settings, local Auto-Off Timer, Session Diagnostics (2-tap reset), and About work');

        // 7b. Diagnostic Logging toggle & Send Diagnostic Log flow
        fs.writeFileSync(path.join(dataDir, 'localsend.log'), '2026-12-18T14:00:00Z INFO app test line\n', 'utf8');
        await ui.click('TB_SETTINGS');
        await ui.click('SET_DIAG');
        assert.ok(/Off/.test(ui.rows.BTN_DIAG_LOG.Text2ndRow));
        await ui.click('BTN_DIAG_LOG');
        assert.strictEqual(client.state.debugLog, true);
        assert.ok(/On/.test(ui.rows.BTN_DIAG_LOG.Text2ndRow));
        await ui.click('BTN_DIAG_SEND_LOG');
        assert.strictEqual(ctrl.activeTab, 'send');
        assert.ok(ctrl.sendSelection && ctrl.sendSelection.isTempLog === true);
        var tempLogPath = ctrl.sendSelection.path;
        assert.strictEqual(fs.existsSync(tempLogPath), true);
        var logBody = fs.readFileSync(tempLogPath, 'utf8');
        assert.ok(logBody.indexOf('app test line') >= 0);
        assert.ok(logBody.indexOf('daemon test line') >= 0);
        await ui.click('SND_PEER_0');
        client.emit('transfer_done', {
            ok: true,
            transfer: { direction: 'out', state: 'done', peerAlias: 'Clean Lemon', currentFile: ctrl.sendSelection.name, filesDone: 1, filesTotal: 1 }
        });
        assert.strictEqual(fs.existsSync(tempLogPath), false, 'temp diagnostic log must be cleaned up after send');
        assert.strictEqual(ctrl.sendSelection, null);

        // Vehicle sleep while diagnostic log is selected unlinks temp log AND clears stale sendSelection
        await ui.click('TB_SETTINGS');
        await ui.click('SET_DIAG');
        await ui.click('BTN_DIAG_SEND_LOG');
        assert.strictEqual(ctrl.activeTab, 'send');
        var sleepTempLogPath = ctrl.sendSelection && ctrl.sendSelection.path;
        assert.ok(sleepTempLogPath && fs.existsSync(sleepTempLogPath));
        ctrl.onVehicleSleep();
        assert.strictEqual(fs.existsSync(sleepTempLogPath), false, 'onVehicleSleep must unlink temp diagnostic log');
        assert.strictEqual(ctrl.sendSelection, null, 'onVehicleSleep must clear stale temp diagnostic log selection');
        assert.strictEqual(ui.vis.SND_SELECTED, false);

        // Sending a file that disappeared (file_not_found) clears stale sendSelection, while peer_unavailable keeps it
        var origSendFile = client.sendFile.bind(client);
        ctrl.sendSelection = { path: '/media/BMW_USB/gone.gpx', name: 'gone.gpx', size: 12, sourceLabel: 'USB Drive' };
        client.pushState({
            peers: [{ id: 'PEER1', alias: 'Clean Lemon', deviceModel: 'iPhone', deviceType: 'mobile', protocol: 'https', trusted: true }]
        });
        client.sendFile = function () {
            var e = new Error('peer gone');
            e.status = 404;
            e.code = 'peer_unavailable';
            return Promise.reject(e);
        };
        await ui.click('SND_PEER_0');
        assert.ok(ctrl.sendSelection && ctrl.sendSelection.name === 'gone.gpx', 'peer_unavailable must preserve sendSelection');
        client.sendFile = function () {
            var e = new Error('file not found');
            e.status = 404;
            e.code = 'file_not_found';
            return Promise.reject(e);
        };
        await ui.click('SND_PEER_0');
        assert.strictEqual(ctrl.sendSelection, null, 'file_not_found must clear stale sendSelection');
        assert.strictEqual(ui.texts.SND_TR_STATUS, 'This file is no longer available.');
        client.sendFile = origSendFile;
        ok('Diagnostic logging toggle, Send Diagnostic Log cleanup on sleep, and file_not_found recovery work');

        // 7c. Older incompatible daemon (without apiVersion and version < 0.3.0) prompts update and refuses incompatible RPCs
        await ui.click('TB_RECEIVE');
        var callsBeforeOld = client.calls.length;
        client.pushState({ apiVersion: undefined, version: '0.2.5', receiving: false, receiveOwner: 'none' });
        assert.strictEqual(ui.texts.RCV_STATUS, 'Service update required');
        assert.ok(/Update MGU LocalSend Service/.test(ui.texts.RCV_HINT));
        await ui.click('BTN_TOGGLE_RCV');
        assert.strictEqual(client.calls.length, callsBeforeOld, 'must not call startReceive against older daemon');
        client.pushState({ apiVersion: 1, version: '0.3.0' });
        assert.strictEqual(ctrl.isDaemonIncompatible(), false);
        ok('incompatible lower daemon version is rejected cleanly with update prompt');

        // 7d. Coded error mapping, HTTP peer indicator, empty version fallback, and hasActiveSession
        var uiMod = require('../apps/localsend/ui_controller');
        assert.strictEqual(uiMod.friendlyError({ code: 'peer_declined' }), 'Transfer was declined on the receiving device.');
        assert.strictEqual(uiMod.friendlyError({ code: 'insecure_peer' }), 'Enable encryption in LocalSend on the receiving device to send files.');
        assert.strictEqual(uiMod.friendlyError({ code: 'tls_mismatch' }), 'Could not verify the receiving device. Refresh nearby devices and try again.');
        assert.strictEqual(uiMod.friendlyError({ code: 'disk_full' }), 'Not enough storage space left on the car. Remove saved files in Settings.');
        assert.strictEqual(uiMod.friendlyError({ code: 'rate_limited' }), 'Too many requests right now. Wait a moment and try again.');
        assert.strictEqual(uiMod.friendlyError({ code: 'unknown_future_code', message: 'raw /var/opt/secret detail' }), 'Something went wrong. Please try again.');
        // HTTP peer renders "Not encrypted" hint in Send tab
        await ui.click('TB_SEND');
        client.pushState({
            peers: [{ id: 'P_HTTP', alias: 'Plain Phone', deviceModel: 'Android', protocol: 'http', trusted: false }]
        });
        assert.ok(/Not encrypted/.test(ui.rows.SND_PEER_0.Text2ndRow));
        // Empty version hides version number in About and Settings
        var prevVer = ctrl.appVersion;
        ctrl.appVersion = '';
        ctrl.renderAbout();
        assert.strictEqual(ui.texts.ABT_BODY.indexOf('Version '), -1);
        await ui.click('TB_SETTINGS');
        assert.strictEqual(ui.rows.SET_ABOUT.Text2ndRow, 'Protocol and open-source credits');
        ctrl.appVersion = prevVer;
        ok('coded error mapping, HTTP peer label, and empty version fallback work cleanly');

        // 8. End-User-First UI Copy Audit across all normal operational screens & ERROR_MESSAGES (excluding ABOUT credits & DIAGNOSTICS debug screen)
        var diagKeys = {
            DIAG_HDR: 1, DIAG_SUMMARY: 1, DIAG_CLIENTS: 1, DIAG_NOTICE: 1,
            BTN_DIAG_REFRESH: 1, BTN_DIAG_LOG: 1, BTN_DIAG_SEND_LOG: 1, BTN_DIAG_RESET: 1
        };
        var normalTexts = [];
        Object.keys(ui.texts).forEach(function (k) {
            if (k.indexOf('ABT_') !== 0 && !diagKeys[k]) {
                normalTexts.push(ui.texts[k]);
            }
        });
        Object.keys(ui.rows).forEach(function (k) {
            if (diagKeys[k]) return;
            if (ui.rows[k].Text1stRow) normalTexts.push(ui.rows[k].Text1stRow);
            if (ui.rows[k].Text2ndRow) normalTexts.push(ui.rows[k].Text2ndRow);
        });
        Object.keys(uiMod.ERROR_MESSAGES).forEach(function (code) {
            normalTexts.push(uiMod.ERROR_MESSAGES[code]);
        });
        var joined = normalTexts.join('\n');
        var forbidden = [
            /mTLS/i, /SHA-256/i, /nftables/i, /systemd/i, /Unix socket/i, /\bdaemon\b/i, /\bIPC\b/,
            /SO_PEERCRED/, /wlan_bridge/, /\/var\/opt\//, /Start Sharing/i, /Stop Sharing/i,
            /peer_unavailable/, /peer_declined/, /insecure_peer/, /tls_mismatch/, /disk_full/, /EACCES/, /ENOSPC/
        ];
        forbidden.forEach(function (re) {
            assert.strictEqual(re.test(joined), false, 'Forbidden UI copy matched ' + re + ' in:\n' + joined);
        });
        var leakedErr = uiMod.friendlyError(new Error('EACCES: permission denied, unlink /var/opt/public/oap/oap_12305/data/secret'));
        assert.strictEqual(leakedErr.indexOf('EACCES'), -1);
        assert.strictEqual(leakedErr.indexOf('/var/opt/'), -1);
        ok('End-User-First copy audit passed across all normal screens and error messages');

        // 9. Vehicle sleep stops active receive immediately (ifIdle: false) & tracks hasActiveSession
        await ui.click('TB_RECEIVE');
        assert.strictEqual(ctrl.hasActiveSession(), false);
        await ui.click('BTN_TOGGLE_RCV');
        assert.strictEqual(client.state.receiving, true);
        assert.strictEqual(ctrl.hasActiveSession(), true);
        ctrl.onVehicleSleep();
        assert.deepStrictEqual(client.calls[client.calls.length - 1], ['stopReceive', false]);
        assert.strictEqual(ctrl.hasActiveSession(), false);
        ok('onVehicleSleep stops active receive session immediately');
    } finally {
        rmrfSync(sandboxRoot);
    }

    // 10. toolbar_icon.js updates ToolbarIcon in-place via static ResourceId or dynamic ResourceBundle handles
    var tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'mgu-tb-icon-test-'));
    try {
        var resDir = path.join(tmpRoot, 'res');
        var ramDir = path.join(tmpRoot, 'ram');
        mkdirpSync(resDir);
        fs.writeFileSync(path.join(resDir, 'tab_send_active.png'), Buffer.from('PNGDATA'));
        fs.writeFileSync(path.join(resDir, 'tab_receive.png'), Buffer.from('PNGDATA2'));

        var setCalls = [];
        var created = [];
        var destroyed = [];
        var handles = { 'tab_receive.png': 101 };
        var failRamOnce = true;

        var fakeRb = {
            getResourceHandle: function (k) { return handles[k]; },
            createResourceHandles: function (arr) {
                var p = arr[0];
                if (failRamOnce && p.indexOf(ramDir) === 0) {
                    failRamOnce = false;
                    return Promise.reject(new Error('RESOURCE_ERROR'));
                }
                created.push(p);
                handles[p] = 200 + created.length;
                return Promise.resolve();
            },
            destroyResourceHandles: function (arr) {
                destroyed.push(arr[0]);
                return Promise.resolve();
            }
        };
        var fakeComp = {
            getResourceBundle: function () { return fakeRb; },
            setValue: function (cell, val, type) {
                setCalls.push([cell, val, type]);
                return Promise.resolve();
            }
        };
        var setter = createToolbarIconSetter({
            ui: { comp: function () { return fakeComp; } },
            rhmiResDir: resDir,
            tmpDir: ramDir,
            runTag: 't1'
        });

        await setter.setIcon('TB_RECEIVE', 'tab_receive.png');
        assert.deepStrictEqual(setCalls[0], ['ToolbarIcon', 'tab_receive.png', 'ResourceId']);

        await setter.setIcon('TB_SEND', 'tab_send_active.png');
        assert.strictEqual(created.length, 1);
        assert.ok(created[0].indexOf(resDir) === 0);
        assert.deepStrictEqual(setCalls[1], ['ToolbarIcon', 201, 'Asset']);

        await setter.setIcon('TB_SEND', 'tab_send_active.png');
        assert.strictEqual(created.length, 1);
        assert.deepStrictEqual(setCalls[2], ['ToolbarIcon', 201, 'Asset']);

        setter.dispose();
        assert.strictEqual(destroyed.length, 1);
        ok('toolbar_icon.js handles static ResourceId, dynamic Asset fallback, caching, and cleanup');
    } finally {
        rmrfSync(tmpRoot);
    }

    console.log('test_app.js: ' + passed + ' passed');
}

run().catch(function (err) {
    console.error(err);
    process.exit(1);
});
