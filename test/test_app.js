'use strict';
/**
 * Unit & UX tests for Design 1 (native BMW LT_State_Wide_Player + toolBar + LT_State_PopupSmall + About).
 */
var assert = require('assert');
var EventEmitter = require('events');
var LocalSendUIController = require('../apps/localsend/ui_controller').LocalSendUIController;

function flushMicrotasks() {
    return new Promise(function (resolve) { setImmediate(resolve); });
}

function createMockUI() {
    var handlers = {};
    var texts = {};
    var rows = {};
    var vis = {};
    var openScreens = { MAIN: true };
    var opened = [];
    var closed = [];

    return {
        handlers: handlers,
        texts: texts,
        rows: rows,
        vis: vis,
        opened: opened,
        closed: closed,
        onClick: function (name, fn) { handlers[name] = fn; },
        text: function (name, val) { texts[name] = String(val); return Promise.resolve(); },
        cells: function (name, row, obj) {
            rows[name] = Object.assign({}, rows[name] || {}, obj);
            return Promise.resolve();
        },
        visible: function (name, on) { vis[name] = !!on; return Promise.resolve(); },
        open: function (name) { openScreens[name] = true; opened.push(name); return Promise.resolve(); },
        close: function (name) { openScreens[name] = false; closed.push(name); return Promise.resolve(); },
        isVisible: function (name) { return !!openScreens[name]; },
        click: function (name) {
            if (!handlers[name]) throw new Error('no click handler for ' + name);
            return Promise.resolve(handlers[name]({}));
        }
    };
}

class MockClient extends EventEmitter {
    constructor() {
        super();
        this.calls = [];
        this.state = {
            version: '0.2.0',
            protocolVersion: '2.2',
            alias: 'Happy Apple',
            fingerprint: 'AABBCC',
            active: false,
            remainingSec: 0,
            autoOffSec: 300,
            autoAcceptTrusted: false,
            peers: [],
            trusted: [{ fingerprint: 'PEER1', alias: 'Clean Lemon', deviceModel: 'iPhone' }],
            storage: { usedBytes: 3145728, inboxBytes: 3145728, outboxBytes: 2457600, inboxCount: 2, outboxCount: 1, maxSpoolBytes: 209715200 },
            usbDrives: [{ name: 'BMW_USB', path: '/media/BMW_USB', freeBytes: 4000000000 }]
        };
        this.inbox = [
            {
                id: 'in1',
                fileName: 'trip_route.gpx',
                size: 493568,
                senderAlias: 'Clean Lemon',
                storedRel: 'in1_trip_route.gpx',
                storedPath: '/var/opt/mgu-localsend/inbox/in1_trip_route.gpx'
            },
            {
                id: 'in2',
                fileName: 'dash_photo.jpg',
                size: 2652160,
                senderAlias: 'Clean Lemon',
                storedRel: 'in2_dash_photo.jpg',
                storedPath: '/var/opt/mgu-localsend/inbox/in2_dash_photo.jpg'
            }
        ];
        this.outbox = [
            { id: 'out1', title: 'drive_log_2026.jsonl', fileName: 'drive_log_2026.jsonl', size: 2457600, sourceApp: 'hybrid_capture' }
        ];
        this.usbTree = {
            '': [
                { name: 'Routes', relPath: 'Routes', isDir: true, size: 0 },
                { name: 'map_backup.gpx', relPath: 'map_backup.gpx', isDir: false, size: 120000 }
            ],
            'Routes': [
                { name: 'alps.gpx', relPath: 'Routes/alps.gpx', isDir: false, size: 84000 }
            ]
        };
    }
    pushState(patch) {
        this.state = Object.assign({}, this.state, patch || {});
        this.emit('state', this.state);
    }
    startSharing(dur, mode) {
        this.calls.push(['startSharing', dur, mode]);
        this.state = Object.assign({}, this.state, {
            active: true,
            remainingSec: mode === 'oneshot' ? 0 : (dur || 300),
            peers: [{ id: 'PEER1', alias: 'Clean Lemon', deviceModel: 'iPhone', deviceType: 'mobile', trusted: true }]
        });
        return Promise.resolve({ ok: true, state: this.state });
    }
    stopSharing() {
        this.calls.push(['stopSharing']);
        this.state = Object.assign({}, this.state, { active: false, remainingSec: 0, peers: [] });
        return Promise.resolve({ ok: true, state: this.state });
    }
    refreshPeers() {
        this.calls.push(['refreshPeers']);
        return Promise.resolve({ ok: true, state: this.state });
    }
    respondIncoming(id, accept) {
        this.calls.push(['respondIncoming', id, accept]);
        this.state = Object.assign({}, this.state, { pendingIncoming: null });
        return Promise.resolve({ ok: true, state: this.state });
    }
    cancelTransfer() {
        this.calls.push(['cancelTransfer']);
        this.state = Object.assign({}, this.state, { activeTransfer: null });
        return Promise.resolve({ ok: true, state: this.state });
    }
    listOutbox() { return Promise.resolve({ ok: true, items: this.outbox.slice() }); }
    listInbox() { return Promise.resolve({ ok: true, items: this.inbox.slice() }); }
    listUSB() { return Promise.resolve({ ok: true, usbDrives: this.state.usbDrives.slice() }); }
    browseUSB(drive, relPath) {
        this.calls.push(['browseUSB', drive, relPath]);
        return Promise.resolve({ ok: true, entries: (this.usbTree[relPath || ''] || []).slice() });
    }
    exportInboxToUSB(id, drive) {
        this.calls.push(['exportInboxToUSB', id, drive]);
        return Promise.resolve({ ok: true, destPath: '/media/' + drive + '/LocalSend/trip_route.gpx' });
    }
    deleteInbox(id) {
        this.calls.push(['deleteInbox', id]);
        this.inbox = this.inbox.filter(function (x) { return x.id !== id; });
        return Promise.resolve({ ok: true });
    }
    clearInbox() {
        this.calls.push(['clearInbox']);
        this.inbox = [];
        return Promise.resolve({ ok: true });
    }
    clearAll(bucket) {
        this.calls.push(['clearAll', bucket]);
        this.inbox = [];
        this.outbox = [];
        this.state = Object.assign({}, this.state, {
            storage: { usedBytes: 0, inboxBytes: 0, outboxBytes: 0, inboxCount: 0, outboxCount: 0, maxSpoolBytes: 209715200 }
        });
        return Promise.resolve({ ok: true, state: this.state });
    }
    sendOutbox(peerId, fileId) {
        this.calls.push(['sendOutbox', peerId, fileId]);
        return Promise.resolve({ ok: true, state: this.state });
    }
    sendInbox(peerId, fileId) {
        this.calls.push(['sendInbox', peerId, fileId]);
        return Promise.resolve({ ok: true, state: this.state });
    }
    sendUSB(peerId, drive, relPath) {
        this.calls.push(['sendUSB', peerId, drive, relPath]);
        return Promise.resolve({ ok: true, state: this.state });
    }
    newRandomName() {
        this.calls.push(['newRandomName']);
        this.state = Object.assign({}, this.state, { alias: 'Silver Mango' });
        return Promise.resolve({ ok: true, state: this.state });
    }
    setSettings(patch) {
        this.calls.push(['setSettings', patch]);
        this.state = Object.assign({}, this.state, patch);
        return Promise.resolve({ ok: true, state: this.state });
    }
    forgetTrusted(fp) {
        this.calls.push(['forgetTrusted', fp]);
        this.state = Object.assign({}, this.state, {
            trusted: this.state.trusted.filter(function (t) { return t.fingerprint !== fp; })
        });
        return Promise.resolve({ ok: true, state: this.state });
    }
}

async function run() {
    var passed = 0;
    function ok(name) {
        passed += 1;
        console.log('  PASS:', name);
    }

    var ui = createMockUI();
    var client = new MockClient();
    var ctrl = new LocalSendUIController({ ui: ui, client: client, version: '0.2.0' });
    ctrl.init();

    // 1. Disconnected state renders clean non-focusable status and zero jargon
    await flushMicrotasks();
    assert.strictEqual(ui.texts.RCV_STATUS, 'Service unavailable');
    assert.strictEqual(ui.vis.TB_RECEIVE_ON, true);
    assert.strictEqual(ui.vis.TB_RECEIVE_OFF, false);
    assert.strictEqual(ui.vis.TB_SEND_ON, false);
    assert.strictEqual(ui.vis.TB_SEND_OFF, true);
    assert.strictEqual(ui.vis.TB_SETTINGS_ON, false);
    assert.strictEqual(ui.vis.TB_SETTINGS_OFF, true);
    ok('disconnected state renders helpful guidance with Receive toolbar highlighted');

    // 2. Connected default state: Receive Offline by default, Start Receiving / Stop Receiving toggle
    client.pushState();
    assert.ok(/Offline/.test(ui.texts.RCV_STATUS));
    assert.ok(/Happy Apple/.test(ui.texts.RCV_STATUS));
    assert.strictEqual(ui.rows.BTN_TOGGLE_RCV.Text1stRow, 'Start Receiving');
    assert.strictEqual(ui.vis.RCV_HDR, true);
    assert.strictEqual(ui.vis.SND_SEL_HDR, false);
    assert.strictEqual(ui.vis.SET_HDR, false);
    assert.strictEqual(ui.vis.BTN_OPEN_INCOMING, false);
    assert.strictEqual(ui.vis.BTN_CANCEL_RCV, false);

    await ui.click('BTN_TOGGLE_RCV');
    assert.strictEqual(client.calls[client.calls.length - 1][0], 'startSharing');
    assert.strictEqual(ui.rows.BTN_TOGGLE_RCV.Text1stRow, 'Stop Receiving');
    assert.ok(/Discoverable/.test(ui.texts.RCV_STATUS));
    ok('Receive starts Offline by default and toggles Start Receiving / Stop Receiving');

    // 3. Incoming transfer auto-opens native BMW modal popup (INCOMING_POPUP) and shows STATUS_POPUP on done
    client.pushState({
        pendingIncoming: {
            transferId: 'tr_99',
            senderAlias: 'Clean Lemon',
            totalFiles: 2,
            totalBytes: 15518924,
            files: [{ fileName: 'trip_route.gpx' }, { fileName: 'dash_clip.mp4' }]
        }
    });
    await flushMicrotasks();
    assert.strictEqual(ui.opened[ui.opened.length - 1], 'INCOMING_POPUP');
    assert.ok(/Clean Lemon/.test(ui.texts.POP_BODY));
    assert.ok(/trip_route\.gpx/.test(ui.texts.POP_BODY));
    await ui.click('BTN_POP_ACCEPT');
    assert.deepStrictEqual(client.calls[client.calls.length - 1], ['respondIncoming', 'tr_99', true]);
    assert.strictEqual(ui.closed[ui.closed.length - 1], 'INCOMING_POPUP');

    client.emit('transfer_done', {
        transfer: { direction: 'in', state: 'done', currentFile: 'trip_route.gpx', filesDone: 1 },
        items: [client.inbox[0]]
    });
    await flushMicrotasks();
    assert.strictEqual(ui.opened[ui.opened.length - 1], 'STATUS_POPUP');
    assert.strictEqual(ui.texts.ST_POP_TITLE, 'File Received');
    assert.ok(/Saved trip_route\.gpx/.test(ui.texts.ST_POP_BODY));
    await ui.click('BTN_ST_POP_OK');
    assert.strictEqual(ui.closed[ui.closed.length - 1], 'STATUS_POPUP');
    ok('incoming transfer opens native LT_State_PopupSmall modal and displays populated STATUS_POPUP on completion');

    // 4. Received Files -> clicking file opens File Details page showing storage path + Copy to USB + Send to Device + 2-tap Delete
    await ui.click('BTN_RECEIVED_FILES');
    assert.strictEqual(ui.opened[ui.opened.length - 1], 'RECEIVED_FILES');
    assert.strictEqual(ui.rows.INBOX_SLOT_0.Text1stRow, 'trip_route.gpx');

    await ui.click('INBOX_SLOT_0');
    assert.strictEqual(ui.opened[ui.opened.length - 1], 'FILE_DETAILS');
    assert.strictEqual(ui.texts.DET_NAME, 'trip_route.gpx');
    assert.ok(/Stored in: \/var\/opt\/mgu-localsend\/inbox\/in1_trip_route\.gpx/.test(ui.texts.DET_META));

    await ui.click('BTN_DET_USB');
    assert.deepStrictEqual(client.calls[client.calls.length - 1], ['exportInboxToUSB', 'in1', 'BMW_USB']);
    assert.ok(/Copied to \/media\/BMW_USB\/LocalSend\/trip_route\.gpx/.test(ui.texts.DET_STATUS));

    // Delete requires two taps
    await ui.click('BTN_DET_DELETE');
    assert.strictEqual(ui.rows.BTN_DET_DELETE.Text1stRow, 'Confirm Delete File');
    assert.strictEqual(client.inbox.length, 2);

    // Send to Device pre-selects this file and switches to Send tab
    await ui.click('BTN_DET_SEND');
    await flushMicrotasks();
    assert.strictEqual(ctrl.activeTab, 'send');
    assert.strictEqual(ui.vis.TB_SEND_ON, true);
    assert.strictEqual(ui.vis.TB_SEND_OFF, false);
    assert.strictEqual(ui.vis.TB_RECEIVE_ON, false);
    assert.strictEqual(ui.vis.TB_RECEIVE_OFF, true);
    assert.ok(/Selected: trip_route\.gpx/.test(ui.texts.SND_SELECTED));
    ok('Received Files opens File Details showing storage location, USB copy, 2-tap delete, and Send handoff');

    // 5. Send tab: real App Files picker & USB Drive folder browser + Nearby Devices send
    await ui.click('BTN_PICK_APP');
    assert.strictEqual(ui.opened[ui.opened.length - 1], 'PICK_APP_FILES');
    assert.strictEqual(ui.rows.PAPP_SLOT_0.Text1stRow, 'drive_log_2026.jsonl');
    await ui.click('PAPP_SLOT_0');
    assert.strictEqual(ui.closed[ui.closed.length - 1], 'PICK_APP_FILES');
    assert.ok(/drive_log_2026\.jsonl/.test(ui.texts.SND_SELECTED));

    // Send selected App File to Clean Lemon
    await ui.click('SND_PEER_0');
    assert.deepStrictEqual(client.calls[client.calls.length - 1], ['sendOutbox', 'PEER1', 'out1']);

    // Browse USB Drive -> enter Routes folder -> pick alps.gpx -> send
    await ui.click('BTN_PICK_USB');
    assert.strictEqual(ui.opened[ui.opened.length - 1], 'PICK_USB_FILES');
    assert.strictEqual(ui.rows.PUSB_SLOT_0.Text1stRow, '[Folder] Routes');
    await ui.click('PUSB_SLOT_0');
    assert.strictEqual(ui.rows.PUSB_SLOT_0.Text1stRow, 'alps.gpx');
    assert.strictEqual(ui.vis.PUSB_UP, true);
    await ui.click('PUSB_SLOT_0');
    assert.strictEqual(ui.closed[ui.closed.length - 1], 'PICK_USB_FILES');
    assert.ok(/alps\.gpx/.test(ui.texts.SND_SELECTED));
    await ui.click('SND_PEER_0');
    assert.deepStrictEqual(client.calls[client.calls.length - 1], ['sendUSB', 'PEER1', 'BMW_USB', 'Routes/alps.gpx']);
    ok('Send tab supports App Files picker, USB folder browsing, and sending to nearby devices');

    // 6. Leaving Send tab when Receive is off tears down oneshot discovery lease
    await ui.click('TB_RECEIVE_OFF');
    await ui.click('BTN_TOGGLE_RCV'); // stop Receive so it's offline
    assert.strictEqual(client.state.active, false);
    await ui.click('TB_SEND_OFF'); // auto-starts oneshot discovery
    assert.strictEqual(client.calls[client.calls.length - 1][0], 'startSharing');
    assert.strictEqual(client.calls[client.calls.length - 1][2], 'oneshot');
    await ui.click('TB_SETTINGS_OFF'); // leaving Send stops oneshot lease cleanly
    await flushMicrotasks();
    assert.strictEqual(client.calls[client.calls.length - 1][0], 'stopSharing');
    ok('Send tab auto-manages short oneshot discovery lease with zero standby drain');

    // 7. Settings tab: Car Name, Auto-Off Timer, Auto-Accept, Trusted Devices, Clear Storage, and scrollable About screen
    assert.strictEqual(ui.vis.TB_SETTINGS_ON, true);
    assert.strictEqual(ui.vis.TB_SETTINGS_OFF, false);
    await ui.click('SET_NAME');
    assert.ok(/Silver Mango/.test(ui.rows.SET_NAME.Text2ndRow));
    await ui.click('SET_TIMER');
    assert.strictEqual(client.state.autoOffSec, 600);
    await ui.click('SET_AUTO_ACCEPT');
    assert.strictEqual(client.state.autoAcceptTrusted, true);

    await ui.click('SET_TRUSTED');
    assert.strictEqual(ui.opened[ui.opened.length - 1], 'TRUSTED_DEVICES');
    await ui.click('TR_SLOT_0'); // first tap arms confirm
    assert.ok(/Confirm Remove/.test(ui.rows.TR_SLOT_0.Text1stRow));
    await ui.click('TR_SLOT_0'); // second tap removes
    assert.deepStrictEqual(client.calls[client.calls.length - 1], ['forgetTrusted', 'PEER1']);

    await ui.click('SET_ABOUT');
    assert.strictEqual(ui.opened[ui.opened.length - 1], 'ABOUT');
    assert.ok(/Version 0\.2\.0/.test(ui.texts.ABT_BODY));
    assert.ok(/LocalSend Protocol: v2\.2/.test(ui.texts.ABT_BODY));
    assert.ok(/Unofficial/.test(ui.texts.ABT_BODY));
    assert.ok(/localgo/.test(ui.texts.ABT_BODY));
    assert.ok(/idrive7-apps/.test(ui.texts.ABT_BODY));
    assert.ok(/Apache-2\.0/.test(ui.texts.ABT_BODY));
    assert.ok(/github\.com\/chyiz\/mgu-localsend/.test(ui.texts.ABT_BODY));
    ok('Settings controls and scrollable About screen (version, protocol v2.2, open-source credits) work');

    // 8. End-User-First UI Copy Audit across all normal operational screens
    var normalTexts = [];
    Object.keys(ui.texts).forEach(function (k) {
        if (k.indexOf('ABT_') !== 0 && k !== 'DET_META' && k !== 'DET_STATUS') {
            normalTexts.push(ui.texts[k]);
        }
    });
    Object.keys(ui.rows).forEach(function (k) {
        if (ui.rows[k].Text1stRow) normalTexts.push(ui.rows[k].Text1stRow);
        if (ui.rows[k].Text2ndRow) normalTexts.push(ui.rows[k].Text2ndRow);
    });
    var joined = normalTexts.join('\n');
    var forbidden = [/mTLS/i, /SHA-256/i, /nftables/i, /systemd/i, /Unix socket/i, /\bdaemon\b/i, /\bIPC\b/, /SO_PEERCRED/, /wlan_bridge/, /Tilt right/i, /Tilt left/i, /Preview Incoming/i, /Start Sharing/i, /Stop Sharing/i];
    forbidden.forEach(function (re) {
        assert.strictEqual(re.test(joined), false, 'Forbidden UI copy matched ' + re + ' in:\n' + joined);
    });
    ok('End-User-First copy audit passed across all normal screens');

    // 9. Vehicle sleep stops active sharing immediately
    await ui.click('TB_RECEIVE_OFF');
    await ui.click('BTN_TOGGLE_RCV');
    assert.strictEqual(client.state.active, true);
    ctrl.onVehicleSleep();
    assert.strictEqual(client.calls[client.calls.length - 1][0], 'stopSharing');
    ok('onVehicleSleep stops active sharing immediately');

    console.log('test_app.js: ' + passed + ' passed');
}

run().catch(function (err) {
    console.error(err);
    process.exit(1);
});
