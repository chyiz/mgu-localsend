'use strict';
/**
 * ui_controller.js - Pure Node 8.16.2 UI state controller for the LocalSend iDrive 7 app.
 *
 * Separated from kit/mgu.js so all screen transitions, double-tap confirmations,
 * formatting, and end-user copy can be unit-tested offline.
 */

var PAGE_SIZE = 8;
var PEER_SLOTS = 6;
var CONFIRM_WINDOW_MS = 5000;
var TIMER_OPTIONS = [180, 300, 600];

function asciiClean(str) {
    return String(str === undefined || str === null ? '' : str)
        .replace(/[^\x20-\x7e]/g, ' ')
        .replace(/\s+/g, ' ')
        .trim();
}

function fmtBytes(b) {
    var n = Number(b || 0);
    if (!isFinite(n) || n < 0) n = 0;
    if (n < 1024) return Math.round(n) + ' B';
    if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
    return (n / (1024 * 1024)).toFixed(1) + ' MB';
}

function fmtCountdown(sec) {
    var s = Math.max(0, Math.floor(sec || 0));
    var m = Math.floor(s / 60);
    var r = s % 60;
    return m + ':' + (r < 10 ? '0' + r : String(r));
}

function fmtMinutes(sec) {
    var m = Math.round((sec || 300) / 60);
    return m + (m === 1 ? ' minute' : ' minutes');
}

function fmtDeviceKind(peer) {
    if (!peer) return 'Device';
    if (peer.deviceModel) return peer.deviceModel;
    if (peer.deviceType === 'mobile') return 'Phone';
    if (peer.deviceType === 'desktop') return 'Computer';
    return 'Device';
}

function plural(n, one, many) {
    return n + ' ' + (n === 1 ? one : many);
}

class LocalSendUIController {
    constructor(opts) {
        this.ui = opts.ui;
        this.client = opts.client;
        this.log = opts.log || { info: function () {}, warn: function () {}, error: function () {} };
        this.nowFn = opts.nowFn || function () { return Date.now(); };

        this.visibleScreen = 'MAIN';
        this.state = null;
        this.connected = false;
        this.notice = '';
        this.noticeUntil = 0;

        // Cached file lists
        this.outbox = [];
        this.inbox = [];
        this.usbDrive = '';
        this.usbPath = '';
        this.usbEntries = [];

        // Paging
        this.sendPage = 0;
        this.inboxPage = 0;

        // Active selection for PEERS / FILE_ACTION
        this.sendTarget = null; // { kind: 'outbox'|'inbox'|'usb', fileId, drive, relPath, label, size }
        this.selectedInboxItem = null;
        this.actionNotice = '';

        // Two-tap confirmations (key -> expiresAtMs)
        this.confirmUntil = Object.create(null);

        // Diff cache so we only push changed cells/visibility to RHMI
        this._rowCache = Object.create(null);
        this._visCache = Object.create(null);
        this._promptedTransferId = '';
    }

    init() {
        var self = this;

        this.ui.onVisible(function (screen, on) {
            if (!on) return;
            self.visibleScreen = screen;
            if (screen === 'SEND') {
                self.reloadOutbox();
            } else if (screen === 'INBOX') {
                self.reloadInbox();
            } else if (screen === 'PEERS') {
                self._ensureDiscoveryForSend();
            }
            self.render();
        });

        // MAIN screen
        this.ui.onClick('BTN_TOGGLE', function () { self.onToggleSharing(); });
        this.ui.onClick('BTN_INCOMING', function () {
            if (self.state && self.state.pendingIncoming) {
                self.ui.open('INCOMING');
            }
        });
        this.ui.onClick('BTN_CANCEL_TR', function () { self.onCancelTransfer(); });
        this.ui.onClick('TAB_SEND', function () {
            self.usbDrive = '';
            self.usbPath = '';
            self.sendPage = 0;
            self.reloadOutbox();
            self.ui.open('SEND');
        });
        this.ui.onClick('TAB_INBOX', function () {
            self.inboxPage = 0;
            self.reloadInbox();
            self.ui.open('INBOX');
        });
        this.ui.onClick('BTN_REFRESH', function () { self.onRefreshPeers(); });
        this.ui.onClick('TAB_SETTINGS', function () { self.ui.open('SETTINGS'); });

        // INCOMING screen
        this.ui.onClick('BTN_ACCEPT', function () { self.onRespondIncoming(true); });
        this.ui.onClick('BTN_DECLINE', function () { self.onRespondIncoming(false); });

        // SEND screen
        this.ui.onClick('SEND_UP', function () { self.onSendUp(); });
        this.ui.onClick('SEND_PREV', function () {
            if (self.sendPage > 0) { self.sendPage -= 1; self.render(); }
        });
        this.ui.onClick('SEND_NEXT', function () {
            self.sendPage += 1;
            self.render();
        });
        for (var i = 0; i < PAGE_SIZE; i++) {
            (function (idx) {
                self.ui.onClick('SEND_SLOT_' + idx, function () { self.onSendSlotClick(idx); });
            })(i);
        }

        // PEERS screen
        this.ui.onClick('BTN_PEER_REFRESH', function () { self.onRefreshPeers(); });
        this.ui.onClick('BTN_PEER_CANCEL', function () { self.onCancelTransfer(); });
        for (var j = 0; j < PEER_SLOTS; j++) {
            (function (idx) {
                self.ui.onClick('PEER_SLOT_' + idx, function () { self.onPeerSlotClick(idx); });
            })(j);
        }

        // INBOX screen
        this.ui.onClick('INBOX_PREV', function () {
            if (self.inboxPage > 0) { self.inboxPage -= 1; self.render(); }
        });
        this.ui.onClick('INBOX_NEXT', function () {
            self.inboxPage += 1;
            self.render();
        });
        this.ui.onClick('BTN_CLEAR_INBOX', function () { self.onClearInbox(); });
        for (var k = 0; k < PAGE_SIZE; k++) {
            (function (idx) {
                self.ui.onClick('INBOX_SLOT_' + idx, function () { self.onInboxSlotClick(idx); });
            })(k);
        }

        // FILE_ACTION screen
        this.ui.onClick('BTN_COPY_USB', function () { self.onCopySelectedToUsb(); });
        this.ui.onClick('BTN_FORWARD', function () { self.onForwardSelected(); });
        this.ui.onClick('BTN_DELETE_FILE', function () { self.onDeleteSelected(); });

        // SETTINGS screen
        this.ui.onClick('SET_NAME', function () { self.onNewRandomName(); });
        this.ui.onClick('SET_TIMER', function () { self.onCycleAutoOff(); });
        this.ui.onClick('SET_APPROVAL', function () { self.onToggleAutoAccept(); });
        this.ui.onClick('SET_TRUSTED', function () { self.onForgetTrusted(); });
        this.ui.onClick('SET_STORAGE', function () { self.onClearStorage(); });

        // Client events
        this.client.on('connected', function () {
            self.connected = true;
            self.reloadOutbox();
            self.reloadInbox();
            self.render();
        });
        this.client.on('disconnected', function () {
            self.connected = false;
            self.state = null;
            self.render();
        });
        this.client.on('state', function (st) {
            self.connected = true;
            self.state = st;
            self._handleIncomingAutoOpen(st);
            self.render();
        });
        this.client.on('transfer_done', function (ev) {
            var tr = ev && ev.transfer;
            if (tr && tr.state === 'done') {
                if (tr.direction === 'in') {
                    self._setNotice('Saved ' + plural(tr.filesDone || 1, 'file', 'files') + ' from ' + (tr.peerAlias || 'device'));
                    self.reloadInbox();
                } else {
                    self._setNotice('Sent to ' + (tr.peerAlias || 'device'));
                }
            } else if (tr && tr.state === 'cancelled') {
                self._setNotice(tr.error || 'Transfer cancelled');
            } else if (tr && tr.state === 'error') {
                self._setNotice(tr.error || 'Transfer could not complete');
            }
            self.render();
        });

        this.render();
    }

    onVehicleSleep() {
        if (this.connected && this.state && this.state.active) {
            this.client.stopSharing().catch(function () {});
        }
    }

    _handleIncomingAutoOpen(st) {
        if (!st || !st.pendingIncoming) {
            this._promptedTransferId = '';
            return;
        }
        var tid = st.pendingIncoming.transferId;
        if (tid && tid !== this._promptedTransferId && this.visibleScreen === 'MAIN') {
            this._promptedTransferId = tid;
            this.ui.open('INCOMING');
        }
    }

    _setNotice(msg) {
        this.notice = asciiClean(msg);
        this.noticeUntil = this.nowFn() + 8000;
    }

    _activeNotice() {
        return this.nowFn() < this.noticeUntil ? this.notice : '';
    }

    _armOrConfirm(key) {
        var now = this.nowFn();
        if (this.confirmUntil[key] && now < this.confirmUntil[key]) {
            delete this.confirmUntil[key];
            return true;
        }
        this.confirmUntil[key] = now + CONFIRM_WINDOW_MS;
        this.render();
        return false;
    }

    _isConfirming(key) {
        return !!(this.confirmUntil[key] && this.nowFn() < this.confirmUntil[key]);
    }

    // --- Actions ---

    onToggleSharing() {
        var self = this;
        if (!this.connected) return;
        if (this.state && this.state.active) {
            this.client.stopSharing().then(function () {
                self._setNotice('Sharing turned off');
                self.render();
            }).catch(function (err) {
                self._setNotice(err.message);
                self.render();
            });
        } else {
            var sec = (this.state && this.state.autoOffSec) || 300;
            this.client.startSharing(sec, 'window').then(function () {
                self._setNotice('');
                self.render();
            }).catch(function (err) {
                self._setNotice(err.message);
                self.render();
            });
        }
    }

    onRefreshPeers() {
        var self = this;
        if (!this.connected) return;
        if (!this.state || !this.state.active) {
            this._ensureDiscoveryForSend();
            return;
        }
        this.client.refreshPeers().then(function () {
            self._setNotice('Searching for nearby devices...');
            self.render();
        }).catch(function (err) {
            self._setNotice(err.message);
            self.render();
        });
    }

    onRespondIncoming(accept) {
        var self = this;
        var pend = this.state && this.state.pendingIncoming;
        if (!pend) {
            this.ui.open('MAIN');
            return;
        }
        this.client.respondIncoming(pend.transferId, accept).then(function () {
            self._setNotice(accept ? ('Receiving from ' + pend.senderAlias + '...') : 'Transfer declined');
            self.ui.open('MAIN');
            self.render();
        }).catch(function (err) {
            self._setNotice(err.message);
            self.ui.open('MAIN');
            self.render();
        });
    }

    onCancelTransfer() {
        var self = this;
        if (!this.connected) return;
        this.client.cancelTransfer().then(function () {
            self._setNotice('Transfer cancelled');
            self.render();
        }).catch(function () {});
    }

    reloadOutbox() {
        var self = this;
        if (!this.connected) return;
        this.client.listOutbox().then(function (resp) {
            self.outbox = (resp && resp.items) || [];
            self.render();
        }).catch(function () {});
    }

    reloadInbox() {
        var self = this;
        if (!this.connected) return;
        this.client.listInbox().then(function (resp) {
            self.inbox = (resp && resp.items) || [];
            self.render();
        }).catch(function () {});
    }

    _loadUsbDir(drive, relPath) {
        var self = this;
        if (!this.connected) return;
        this.client.browseUsb(drive, relPath).then(function (resp) {
            self.usbDrive = drive;
            self.usbPath = relPath || '';
            self.usbEntries = (resp && resp.entries) || [];
            self.sendPage = 0;
            self.render();
        }).catch(function (err) {
            self._setNotice(err.message);
            self.render();
        });
    }

    _sendRows() {
        if (this.usbDrive) {
            return this.usbEntries.map(function (e) {
                return {
                    kind: e.isDir ? 'usb_dir' : 'usb_file',
                    name: e.name,
                    relPath: e.relPath,
                    size: e.size,
                    row1: e.isDir ? ('[Folder] ' + e.name) : e.name,
                    row2: e.isDir ? 'Open folder' : fmtBytes(e.size)
                };
            });
        }
        var rows = [];
        for (var i = 0; i < this.outbox.length; i++) {
            var it = this.outbox[i];
            rows.push({
                kind: 'outbox',
                item: it,
                row1: it.title || it.fileName,
                row2: fmtBytes(it.size) + (it.sourceApp ? (' - from ' + it.sourceApp) : '')
            });
        }
        var drives = (this.state && this.state.usbDrives) || [];
        for (var j = 0; j < drives.length; j++) {
            var d = drives[j];
            rows.push({
                kind: 'usb_drive',
                drive: d.name,
                row1: 'USB Drive: ' + d.name,
                row2: 'Browse files on USB'
            });
        }
        return rows;
    }

    onSendUp() {
        if (!this.usbDrive) return;
        if (!this.usbPath) {
            this.usbDrive = '';
            this.usbEntries = [];
            this.sendPage = 0;
            this.render();
            return;
        }
        var idx = this.usbPath.lastIndexOf('/');
        var parent = idx > 0 ? this.usbPath.slice(0, idx) : '';
        this._loadUsbDir(this.usbDrive, parent);
    }

    onSendSlotClick(slotIdx) {
        var rows = this._sendRows();
        var item = rows[this.sendPage * PAGE_SIZE + slotIdx];
        if (!item) return;
        if (item.kind === 'usb_drive') {
            this._loadUsbDir(item.drive, '');
            return;
        }
        if (item.kind === 'usb_dir') {
            this._loadUsbDir(this.usbDrive, item.relPath);
            return;
        }
        if (item.kind === 'outbox') {
            this.sendTarget = {
                kind: 'outbox',
                fileId: item.item.id,
                label: item.item.title || item.item.fileName,
                size: item.item.size
            };
        } else if (item.kind === 'usb_file') {
            this.sendTarget = {
                kind: 'usb',
                drive: this.usbDrive,
                relPath: item.relPath,
                label: item.name,
                size: item.size
            };
        }
        this._ensureDiscoveryForSend();
        this.ui.open('PEERS');
        this.render();
    }

    _ensureDiscoveryForSend() {
        var self = this;
        if (!this.connected) return;
        if (!this.state || !this.state.active) {
            // Short on-demand lease solely to locate a peer and send.
            this.client.startSharing(90, 'oneshot').catch(function (err) {
                self._setNotice(err.message);
                self.render();
            });
        } else {
            this.client.refreshPeers().catch(function () {});
        }
    }

    onPeerSlotClick(slotIdx) {
        var self = this;
        var peers = (this.state && this.state.peers) || [];
        var peer = peers[slotIdx];
        if (!peer || !this.sendTarget) return;

        var t = this.sendTarget;
        var p;
        if (t.kind === 'outbox') {
            p = this.client.sendOutbox(peer.id, t.fileId);
        } else if (t.kind === 'inbox') {
            p = this.client.sendInbox(peer.id, t.fileId);
        } else if (t.kind === 'usb') {
            p = this.client.sendUsb(peer.id, t.drive, t.relPath);
        } else {
            return;
        }
        p.then(function () {
            self._setNotice('Sending to ' + peer.alias + '...');
            self.render();
        }).catch(function (err) {
            self._setNotice(err.message);
            self.render();
        });
    }

    onInboxSlotClick(slotIdx) {
        var item = this.inbox[this.inboxPage * PAGE_SIZE + slotIdx];
        if (!item) return;
        this.selectedInboxItem = item;
        this.actionNotice = '';
        delete this.confirmUntil.delete_file;
        this.ui.open('FILE_ACTION');
        this.render();
    }

    onClearInbox() {
        var self = this;
        if (!this.connected || this.inbox.length === 0) return;
        if (!this._armOrConfirm('clear_inbox')) return;
        this.client.clearInbox().then(function () {
            self.inbox = [];
            self.inboxPage = 0;
            self._setNotice('All received files cleared');
            self.render();
        }).catch(function (err) {
            self._setNotice(err.message);
            self.render();
        });
    }

    onCopySelectedToUsb() {
        var self = this;
        if (!this.selectedInboxItem) return;
        var drives = (this.state && this.state.usbDrives) || [];
        if (drives.length === 0) {
            this.actionNotice = 'Insert a USB drive first';
            this.render();
            return;
        }
        var driveName = drives[0].name;
        this.client.exportInboxToUsb(this.selectedInboxItem.id, driveName).then(function () {
            self.actionNotice = 'Copied to LocalSend folder on ' + driveName;
            self.render();
        }).catch(function (err) {
            self.actionNotice = err.message;
            self.render();
        });
    }

    onForwardSelected() {
        if (!this.selectedInboxItem) return;
        this.sendTarget = {
            kind: 'inbox',
            fileId: this.selectedInboxItem.id,
            label: this.selectedInboxItem.fileName,
            size: this.selectedInboxItem.size
        };
        this._ensureDiscoveryForSend();
        this.ui.open('PEERS');
        this.render();
    }

    onDeleteSelected() {
        var self = this;
        if (!this.selectedInboxItem) return;
        if (!this._armOrConfirm('delete_file')) return;
        var id = this.selectedInboxItem.id;
        this.client.deleteInbox(id).then(function () {
            self.selectedInboxItem = null;
            self.reloadInbox();
            self._setNotice('File deleted');
            self.ui.open('INBOX');
            self.render();
        }).catch(function (err) {
            self.actionNotice = err.message;
            self.render();
        });
    }

    onNewRandomName() {
        var self = this;
        if (!this.connected) return;
        this.client.newRandomName().then(function () {
            self.render();
        }).catch(function () {});
    }

    onCycleAutoOff() {
        var self = this;
        if (!this.connected || !this.state) return;
        var cur = this.state.autoOffSec || 300;
        var idx = TIMER_OPTIONS.indexOf(cur);
        var next = TIMER_OPTIONS[(idx + 1) % TIMER_OPTIONS.length];
        this.client.setSettings({ autoOffSec: next }).then(function () {
            self.render();
        }).catch(function () {});
    }

    onToggleAutoAccept() {
        var self = this;
        if (!this.connected || !this.state) return;
        this.client.setSettings({ autoAcceptTrusted: !this.state.autoAcceptTrusted }).then(function () {
            self.render();
        }).catch(function () {});
    }

    onForgetTrusted() {
        var self = this;
        var trusted = (this.state && this.state.trusted) || [];
        if (!this.connected || trusted.length === 0) return;
        if (!this._armOrConfirm('forget_trusted')) return;
        this.client.forgetTrusted('*').then(function () {
            self.render();
        }).catch(function () {});
    }

    onClearStorage() {
        var self = this;
        if (!this.connected) return;
        if (!this._armOrConfirm('clear_storage')) return;
        this.client.clearAll('all').then(function () {
            self.inbox = [];
            self.outbox = [];
            self.render();
        }).catch(function () {});
    }

    // --- Rendering ---

    _setTwoRow(name, r1, r2) {
        var a = asciiClean(r1);
        var b = asciiClean(r2);
        var k = a + '\n' + b;
        if (this._rowCache[name] === k) return;
        this._rowCache[name] = k;
        this.ui.cells(name, 0, { Text1stRow: a, Text2ndRow: b });
    }

    _setButton(name, text) {
        var a = asciiClean(text);
        if (this._rowCache[name] === a) return;
        this._rowCache[name] = a;
        this.ui.text(name, a);
    }

    _setVisible(name, on) {
        var b = !!on;
        if (this._visCache[name] === b) return;
        this._visCache[name] = b;
        this.ui.visible(name, b);
    }

    render() {
        this._renderMain();
        if (this.visibleScreen === 'INCOMING') this._renderIncoming();
        if (this.visibleScreen === 'SEND') this._renderSend();
        if (this.visibleScreen === 'PEERS') this._renderPeers();
        if (this.visibleScreen === 'INBOX') this._renderInbox();
        if (this.visibleScreen === 'FILE_ACTION') this._renderFileAction();
        if (this.visibleScreen === 'SETTINGS') this._renderSettings();
    }

    _renderMain() {
        var st = this.state;
        var notice = this._activeNotice();

        if (!this.connected || !st) {
            this._setTwoRow(
                'ROW_STATUS',
                'LocalSend is not ready yet',
                'Restart the car to finish setting up LocalSend.'
            );
            this._setTwoRow('BTN_TOGGLE', 'Start Sharing', 'Waiting for LocalSend to start');
            this._setVisible('BTN_INCOMING', false);
            this._setVisible('BTN_CANCEL_TR', false);
            this._setVisible('BTN_REFRESH', false);
            this._setTwoRow('TAB_SEND', 'Send Files', 'Unavailable');
            this._setTwoRow('TAB_INBOX', 'Received Files', 'Unavailable');
            this._setTwoRow('TAB_SETTINGS', 'Settings', 'Unavailable');
            return;
        }

        var tr = st.activeTransfer;
        var isTransferring = !!(tr && (tr.state === 'waiting' || tr.state === 'transferring'));
        var peers = st.peers || [];

        if (isTransferring) {
            var dirLabel = tr.direction === 'in' ? 'Receiving from ' : 'Sending to ';
            var head = tr.state === 'waiting'
                ? ('Waiting for ' + (tr.peerAlias || 'device') + ' to accept...')
                : (dirLabel + (tr.peerAlias || 'device') + ' - ' + (tr.percent || 0) + '%');
            var sub = (tr.currentFile || 'Transferring') + ' (' + (tr.filesDone || 0) + '/' + (tr.filesTotal || 1) + ')';
            this._setTwoRow('ROW_STATUS', head, sub);
        } else if (st.active) {
            var timeStr = st.remainingSec > 0 ? (' (' + fmtCountdown(st.remainingSec) + ' left)') : '';
            var peerLine = peers.length > 0
                ? ('Visible as ' + st.alias + ' - ' + plural(peers.length, 'device', 'devices') + ' nearby')
                : ('Visible as ' + st.alias + ' - Open LocalSend on your phone');
            this._setTwoRow('ROW_STATUS', 'Ready to share' + timeStr, notice || peerLine);
        } else {
            this._setTwoRow(
                'ROW_STATUS',
                'Sharing is off',
                notice || ('Tap Start Sharing to connect as ' + st.alias)
            );
        }

        if (st.active) {
            this._setTwoRow('BTN_TOGGLE', 'Stop Sharing', 'Turn off immediately to save power');
        } else {
            this._setTwoRow('BTN_TOGGLE', 'Start Sharing', 'Turns off automatically after ' + fmtMinutes(st.autoOffSec));
        }

        var pend = st.pendingIncoming;
        this._setVisible('BTN_INCOMING', !!pend);
        if (pend) {
            this._setTwoRow(
                'BTN_INCOMING',
                'Incoming from ' + pend.senderAlias,
                plural(pend.totalFiles, 'file', 'files') + ' (' + fmtBytes(pend.totalBytes) + ') - Tap to accept or decline'
            );
        }

        this._setVisible('BTN_CANCEL_TR', isTransferring);
        this._setVisible('BTN_REFRESH', !!st.active);

        var outCount = (st.storage && st.storage.outboxCount) || 0;
        var usbCount = (st.usbDrives && st.usbDrives.length) || 0;
        var sendSub = plural(outCount, 'file', 'files') + ' ready';
        if (usbCount > 0) sendSub += ' - ' + plural(usbCount, 'USB drive', 'USB drives');
        this._setTwoRow('TAB_SEND', 'Send Files', sendSub);

        var inCount = (st.storage && st.storage.inboxCount) || 0;
        var inBytes = (st.storage && st.storage.inboxBytes) || 0;
        this._setTwoRow(
            'TAB_INBOX',
            'Received Files',
            inCount > 0 ? (plural(inCount, 'file', 'files') + ' (' + fmtBytes(inBytes) + ')') : 'No files received yet'
        );

        this._setTwoRow(
            'TAB_SETTINGS',
            'Settings',
            st.alias + ' - ' + fmtMinutes(st.autoOffSec) + ' - ' + (st.autoAcceptTrusted ? 'Auto-Accept Trusted' : 'Always Ask')
        );
    }

    _renderIncoming() {
        var pend = this.state && this.state.pendingIncoming;
        if (!pend) {
            this._setTwoRow('INC_SUMMARY', 'No pending transfer', 'This request has ended.');
            this._setVisible('BTN_ACCEPT', false);
            this._setVisible('BTN_DECLINE', false);
            return;
        }
        var names = (pend.files || []).slice(0, 2).map(function (f) { return f.fileName; }).join(', ');
        if ((pend.files || []).length > 2) names += ', ...';
        this._setTwoRow(
            'INC_SUMMARY',
            pend.senderAlias + ' wants to send ' + plural(pend.totalFiles, 'file', 'files'),
            fmtBytes(pend.totalBytes) + (names ? (' - ' + names) : '')
        );
        this._setVisible('BTN_ACCEPT', true);
        this._setVisible('BTN_DECLINE', true);
        this._setTwoRow('BTN_ACCEPT', 'Accept Transfer', 'Save to Received Files');
        this._setTwoRow('BTN_DECLINE', 'Decline', 'Reject this transfer');
    }

    _renderSend() {
        var rows = this._sendRows();
        var totalPages = Math.max(1, Math.ceil(rows.length / PAGE_SIZE));
        if (this.sendPage >= totalPages) this.sendPage = totalPages - 1;

        if (this.usbDrive) {
            var loc = this.usbDrive + (this.usbPath ? ('/' + this.usbPath) : '');
            this._setTwoRow('SEND_INFO', 'USB: ' + loc, rows.length > 0 ? plural(rows.length, 'item', 'items') : 'This folder is empty');
            this._setVisible('SEND_UP', true);
            this._setButton('SEND_UP', this.usbPath ? 'Up One Folder' : 'Back to Send Files');
        } else {
            this._setTwoRow(
                'SEND_INFO',
                'Ready to Send',
                rows.length > 0 ? 'Choose a file or USB drive below' : 'No files queued and no USB drive connected'
            );
            this._setVisible('SEND_UP', false);
        }

        var start = this.sendPage * PAGE_SIZE;
        for (var i = 0; i < PAGE_SIZE; i++) {
            var row = rows[start + i];
            var slot = 'SEND_SLOT_' + i;
            if (row) {
                this._setVisible(slot, true);
                this._setTwoRow(slot, row.row1, row.row2);
            } else {
                this._setVisible(slot, false);
            }
        }
        this._setVisible('SEND_PREV', this.sendPage > 0);
        this._setVisible('SEND_NEXT', this.sendPage + 1 < totalPages);
    }

    _renderPeers() {
        var st = this.state;
        var peers = (st && st.peers) || [];
        var tr = st && st.activeTransfer;
        var isSending = !!(tr && tr.direction === 'out' && (tr.state === 'waiting' || tr.state === 'transferring'));
        var notice = this._activeNotice();

        if (isSending) {
            var title = tr.state === 'waiting'
                ? ('Waiting for ' + tr.peerAlias + ' to accept...')
                : ('Sending to ' + tr.peerAlias + ' - ' + (tr.percent || 0) + '%');
            this._setTwoRow('PEER_INFO', title, tr.currentFile || '');
        } else if (this.sendTarget) {
            var sub = notice || (peers.length > 0
                ? 'Tap a device below to send'
                : 'Connect your phone to CarPlay or car Wi-Fi, then open LocalSend');
            this._setTwoRow('PEER_INFO', 'Send: ' + this.sendTarget.label + ' (' + fmtBytes(this.sendTarget.size) + ')', sub);
        } else {
            this._setTwoRow('PEER_INFO', 'Choose a Device', notice || 'Select a file from Send Files first');
        }

        for (var i = 0; i < PEER_SLOTS; i++) {
            var peer = peers[i];
            var slot = 'PEER_SLOT_' + i;
            if (peer && !isSending) {
                this._setVisible(slot, true);
                var detail = fmtDeviceKind(peer) + (peer.trusted ? ' - Trusted' : '');
                this._setTwoRow(slot, peer.alias, detail);
            } else {
                this._setVisible(slot, false);
            }
        }
        this._setVisible('BTN_PEER_REFRESH', !isSending);
        this._setVisible('BTN_PEER_CANCEL', isSending);
    }

    _renderInbox() {
        var total = this.inbox.length;
        var totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE));
        if (this.inboxPage >= totalPages) this.inboxPage = totalPages - 1;

        var totalBytes = 0;
        for (var n = 0; n < total; n++) totalBytes += (this.inbox[n].size || 0);

        this._setTwoRow(
            'INBOX_INFO',
            total > 0 ? (plural(total, 'received file', 'received files') + ' (' + fmtBytes(totalBytes) + ')') : 'No received files yet',
            this._activeNotice() || (total > 0 ? 'Tap a file to copy to USB, send, or delete' : 'Start Sharing and send a file from LocalSend on your phone')
        );

        var start = this.inboxPage * PAGE_SIZE;
        for (var i = 0; i < PAGE_SIZE; i++) {
            var it = this.inbox[start + i];
            var slot = 'INBOX_SLOT_' + i;
            if (it) {
                this._setVisible(slot, true);
                var sub = fmtBytes(it.size) + (it.senderAlias ? (' - from ' + it.senderAlias) : '');
                this._setTwoRow(slot, it.fileName, sub);
            } else {
                this._setVisible(slot, false);
            }
        }
        this._setVisible('INBOX_PREV', this.inboxPage > 0);
        this._setVisible('INBOX_NEXT', this.inboxPage + 1 < totalPages);
        this._setVisible('BTN_CLEAR_INBOX', total > 0);
        if (total > 0) {
            this._setButton(
                'BTN_CLEAR_INBOX',
                this._isConfirming('clear_inbox') ? 'Press again to delete all received files' : 'Clear All Received Files (Press Twice)'
            );
        }
    }

    _renderFileAction() {
        var it = this.selectedInboxItem;
        if (!it) {
            this._setTwoRow('ACT_INFO', 'No file selected', 'Return to Received Files');
            this._setVisible('ACT_STATUS', false);
            this._setVisible('BTN_COPY_USB', false);
            this._setVisible('BTN_FORWARD', false);
            this._setVisible('BTN_DELETE_FILE', false);
            return;
        }
        this._setTwoRow(
            'ACT_INFO',
            it.fileName,
            fmtBytes(it.size) + (it.senderAlias ? (' - Received from ' + it.senderAlias) : '')
        );
        this._setVisible('ACT_STATUS', !!this.actionNotice);
        if (this.actionNotice) {
            this._setTwoRow('ACT_STATUS', 'Status', this.actionNotice);
        }
        var drives = (this.state && this.state.usbDrives) || [];
        this._setVisible('BTN_COPY_USB', true);
        this._setTwoRow(
            'BTN_COPY_USB',
            'Copy to USB Drive',
            drives.length > 0 ? ('Save to ' + drives[0].name) : 'Insert a USB drive to copy'
        );
        this._setVisible('BTN_FORWARD', true);
        this._setTwoRow('BTN_FORWARD', 'Send to Another Device', 'Share this file via LocalSend');
        this._setVisible('BTN_DELETE_FILE', true);
        this._setTwoRow(
            'BTN_DELETE_FILE',
            this._isConfirming('delete_file') ? 'Press again to delete' : 'Delete File',
            'Remove this file from the car'
        );
    }

    _renderSettings() {
        var st = this.state;
        if (!st) return;

        this._setTwoRow('SET_NAME', 'Device Name: ' + st.alias, 'Tap to generate a new random name');
        this._setTwoRow('SET_TIMER', 'Auto-Off Timer: ' + fmtMinutes(st.autoOffSec), 'Tap to change (3, 5, or 10 minutes)');
        this._setTwoRow(
            'SET_APPROVAL',
            'Incoming Transfers: ' + (st.autoAcceptTrusted ? 'Auto-Accept Trusted' : 'Always Ask'),
            st.autoAcceptTrusted ? 'Trusted devices save automatically while sharing is on' : 'Ask before accepting every incoming file'
        );

        var trustedCount = (st.trusted && st.trusted.length) || 0;
        this._setTwoRow(
            'SET_TRUSTED',
            'Trusted Devices: ' + plural(trustedCount, 'device', 'devices'),
            trustedCount === 0
                ? 'Devices you accept appear here'
                : (this._isConfirming('forget_trusted') ? 'Press again to forget all trusted devices' : 'Press twice to forget all trusted devices')
        );

        var used = (st.storage && st.storage.usedBytes) || 0;
        var cap = (st.storage && st.storage.maxSpoolBytes) || (200 * 1024 * 1024);
        this._setTwoRow(
            'SET_STORAGE',
            'Storage Used: ' + fmtBytes(used) + ' of ' + fmtBytes(cap),
            this._isConfirming('clear_storage') ? 'Press again to clear all saved files' : 'Press twice to clear all saved files'
        );
    }
}

module.exports = {
    LocalSendUIController: LocalSendUIController,
    fmtBytes: fmtBytes,
    fmtCountdown: fmtCountdown,
    fmtMinutes: fmtMinutes
};
