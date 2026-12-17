'use strict';
/**
 * ui_controller.js - Design 1 native BMW iDrive 7 split-screen controller for MGU LocalSend.
 *
 * Layout:
 *   - MAIN (LT_State_Wide_Player) + MAIN_TOOLBAR (native vertical control rail: Receive / Send / Settings)
 *   - INCOMING_POPUP (LT_State_PopupSmall) for modal Accept / Decline on incoming transfers
 *   - STATUS_POPUP (LT_State_PopupSmall) for completion feedback with OK button + auto-close
 *   - LT_State_Wide drill-down screens: RECEIVED_FILES, FILE_DETAILS, PICK_APP_FILES,
 *     PICK_USB_FILES, TRUSTED_DEVICES, ABOUT
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */

var PAGE_SIZE = 8;
var PEER_SLOTS = 5;
var TRUSTED_SLOTS = 6;
var TIMER_CHOICES = [180, 300, 600]; // 3 min, 5 min, 10 min

function formatBytes(n) {
    var num = Number(n) || 0;
    if (num < 1024) return num + ' B';
    if (num < 1024 * 1024) return (num / 1024).toFixed(num < 10 * 1024 ? 1 : 0) + ' KB';
    if (num < 1024 * 1024 * 1024) return (num / (1024 * 1024)).toFixed(1) + ' MB';
    return (num / (1024 * 1024 * 1024)).toFixed(2) + ' GB';
}

function formatCountdown(sec) {
    var s = Math.max(0, Math.floor(Number(sec) || 0));
    var m = Math.floor(s / 60);
    var r = s % 60;
    return m + ':' + (r < 10 ? '0' + r : String(r));
}

function formatTimerLabel(sec) {
    var m = Math.round((Number(sec) || 300) / 60);
    return m + (m === 1 ? ' minute' : ' minutes');
}

function peerSubtitle(peer) {
    var parts = [];
    if (peer.deviceModel) parts.push(peer.deviceModel);
    else if (peer.deviceType) {
        var t = String(peer.deviceType);
        parts.push(t.charAt(0).toUpperCase() + t.slice(1));
    }
    if (peer.trusted) parts.push('Trusted');
    return parts.length ? parts.join(' - ') : 'Nearby device';
}

function friendlyError(err) {
    var raw = err && err.message ? String(err.message) : String(err || '');
    if (!raw) return 'Something went wrong. Please try again.';
    if (/CarPlay|Wi-Fi|wifi/i.test(raw)) return 'Connect your phone to CarPlay or car Wi-Fi first.';
    if (/Declined/i.test(raw)) return 'Transfer was declined on the receiving device.';
    if (/busy/i.test(raw)) return 'The receiving device is busy with another transfer.';
    if (/PIN/i.test(raw)) return 'The receiving device requires a PIN.';
    if (/no longer available/i.test(raw)) return 'Device is no longer nearby. Refresh and try again.';
    if (/USB drive/i.test(raw)) return 'Insert a USB drive and try again.';
    if (/storage limit|free space/i.test(raw)) return 'Not enough storage space left. Clear saved files in Settings.';
    if (/connect|ENOENT|ECONNREFUSED|timeout/i.test(raw)) return 'LocalSend Service is unavailable. Check MGU Store.';
    return raw;
}

function LocalSendUIController(opts) {
    this.ui = opts.ui;
    this.client = opts.client;
    this.log = opts.log || { info: function () {}, warn: function () {}, error: function () {} };
    this.appVersion = (opts && opts.version) || '0.2.2';
    this.setToolbarIcon = (opts && opts.setToolbarIcon) || null;
    // Matches initial static icons declared in app.json MAIN_TOOLBAR
    this.toolbarIcons = {
        TB_RECEIVE: 'tab_receive_active.png',
        TB_SEND: 'tab_send.png',
        TB_SETTINGS: 'tab_settings.png'
    };

    this.connected = false;
    this.state = null;
    this.activeTab = 'receive'; // 'receive' | 'send' | 'settings'
    this.receiveExplicitActive = false;
    this.sendDiscoveryLease = false;
    this.ownOutboundSend = false;

    // Temporary inline notices
    this.receiveNotice = '';
    this.receiveNoticeUntil = 0;
    this.sendNotice = '';
    this.sendNoticeUntil = 0;
    this.detailStatus = '';

    // Pending incoming popup & status popup tracking
    this.lastPromptedTransferId = null;
    this.popupOpen = false;
    this.statusPopupTimer = null;

    // Send selection: { source: 'outbox'|'inbox'|'usb', id?, drive?, relPath?, name, size, sourceLabel }
    this.sendSelection = null;

    // Cached lists & pagination
    this.outboxItems = [];
    this.inboxItems = [];
    this.inboxPage = 0;
    this.inboxPickerMode = false;
    this.selectedInboxItem = null;

    this.appPickPage = 0;
    this.usbDrives = [];
    this.usbDrive = null;
    this.usbRelPath = '';
    this.usbEntries = [];
    this.usbPage = 0;

    // Two-tap confirmations (expire after 5s)
    this.confirmKey = null;
    this.confirmUntil = 0;
}

LocalSendUIController.prototype.init = function () {
    var self = this;
    var ui = this.ui;

    // Side BMW toolbar tabs (3 fixed buttons — never hidden/reordered)
    ui.onClick('TB_RECEIVE', function () { return self.switchTab('receive'); });
    ui.onClick('TB_SEND', function () { return self.switchTab('send'); });
    ui.onClick('TB_SETTINGS', function () { return self.switchTab('settings'); });

    // Receive tab actions
    ui.onClick('BTN_TOGGLE_RCV', function () { return self.onToggleReceive(); });
    ui.onClick('BTN_OPEN_INCOMING', function () {
        if (self.state && self.state.pendingIncoming) {
            self.popupOpen = true;
            return self.renderIncomingPopup().then(function () { return ui.open('INCOMING_POPUP'); });
        }
    });
    ui.onClick('BTN_CANCEL_RCV', function () { return self.onCancelTransfer(); });
    ui.onClick('BTN_RECEIVED_FILES', function () { return self.openReceivedFiles(false); });

    // Incoming Transfer native BMW modal popup
    ui.onClick('BTN_POP_ACCEPT', function () { return self.onRespondIncoming(true); });
    ui.onClick('BTN_POP_DECLINE', function () { return self.onRespondIncoming(false); });

    // Completion / Status native BMW popup
    ui.onClick('BTN_ST_POP_OK', function () { return self.closeStatusPopup(); });

    // Send tab actions
    ui.onClick('BTN_PICK_APP', function () { return self.openAppPicker(); });
    ui.onClick('BTN_PICK_USB', function () { return self.openUsbPicker(); });
    ui.onClick('BTN_PICK_RCV', function () { return self.openReceivedFiles(true); });
    ui.onClick('BTN_SND_CANCEL', function () { return self.onCancelTransfer(); });
    ui.onClick('BTN_SND_REFRESH', function () { return self.onRefreshPeers(); });
    for (var pi = 0; pi < PEER_SLOTS; pi++) {
        (function (idx) {
            ui.onClick('SND_PEER_' + idx, function () { return self.onPeerClick(idx); });
        })(pi);
    }

    // Settings tab actions
    ui.onClick('SET_NAME', function () { return self.onNewRandomName(); });
    ui.onClick('SET_TIMER', function () { return self.onCycleTimer(); });
    ui.onClick('SET_AUTO_ACCEPT', function () { return self.onToggleAutoAccept(); });
    ui.onClick('SET_TRUSTED', function () { return self.openTrustedDevices(); });
    ui.onClick('SET_STORAGE', function () { return self.onClearAllStorage(); });
    ui.onClick('SET_ABOUT', function () { return self.openAbout(); });

    // Received Files sub-screen
    for (var ii = 0; ii < PAGE_SIZE; ii++) {
        (function (idx) {
            ui.onClick('INBOX_SLOT_' + idx, function () { return self.onInboxSlotClick(idx); });
        })(ii);
    }
    ui.onClick('INBOX_PREV', function () {
        if (self.inboxPage > 0) { self.inboxPage--; self.renderReceivedFiles(); }
    });
    ui.onClick('INBOX_NEXT', function () {
        var maxP = Math.max(0, Math.ceil(self.inboxItems.length / PAGE_SIZE) - 1);
        if (self.inboxPage < maxP) { self.inboxPage++; self.renderReceivedFiles(); }
    });
    ui.onClick('BTN_CLEAR_INBOX', function () { return self.onClearInbox(); });

    // File Details sub-screen
    ui.onClick('BTN_DET_USB', function () { return self.onCopyDetailToUSB(); });
    ui.onClick('BTN_DET_SEND', function () { return self.onSendDetailFile(); });
    ui.onClick('BTN_DET_DELETE', function () { return self.onDeleteDetailFile(); });

    // App Files Picker sub-screen
    for (var ai = 0; ai < PAGE_SIZE; ai++) {
        (function (idx) {
            ui.onClick('PAPP_SLOT_' + idx, function () { return self.onAppPickSlotClick(idx); });
        })(ai);
    }
    ui.onClick('PAPP_PREV', function () {
        if (self.appPickPage > 0) { self.appPickPage--; self.renderAppPicker(); }
    });
    ui.onClick('PAPP_NEXT', function () {
        var maxP = Math.max(0, Math.ceil(self.outboxItems.length / PAGE_SIZE) - 1);
        if (self.appPickPage < maxP) { self.appPickPage++; self.renderAppPicker(); }
    });

    // USB Drive Picker sub-screen
    ui.onClick('PUSB_UP', function () { return self.onUsbUp(); });
    for (var u = 0; u < PAGE_SIZE; u++) {
        (function (idx) {
            ui.onClick('PUSB_SLOT_' + idx, function () { return self.onUsbSlotClick(idx); });
        })(u);
    }
    ui.onClick('PUSB_PREV', function () {
        if (self.usbPage > 0) { self.usbPage--; self.renderUsbPicker(); }
    });
    ui.onClick('PUSB_NEXT', function () {
        var list = self.usbDrive ? self.usbEntries : self.usbDrives;
        var maxP = Math.max(0, Math.ceil(list.length / PAGE_SIZE) - 1);
        if (self.usbPage < maxP) { self.usbPage++; self.renderUsbPicker(); }
    });

    // Trusted Devices sub-screen
    for (var ti = 0; ti < TRUSTED_SLOTS; ti++) {
        (function (idx) {
            ui.onClick('TR_SLOT_' + idx, function () { return self.onForgetTrustedSlot(idx); });
        })(ti);
    }

    // Client event subscriptions
    this.client.on('connected', function () {
        self.connected = true;
        self.render();
    });
    this.client.on('disconnected', function () {
        self.connected = false;
        self.receiveExplicitActive = false;
        self.sendDiscoveryLease = false;
        self.ownOutboundSend = false;
        self.render();
    });
    this.client.on('state', function (st) {
        self.connected = true;
        self.state = st;
        if (!st || !st.active) {
            self.receiveExplicitActive = false;
            self.sendDiscoveryLease = false;
        }
        self.handleIncomingStateChange(st);
        self.render();
    });
    this.client.on('transfer_done', function (ev) {
        self.handleTransferDone(ev);
    });

    this.syncToolbarSelection();
    this.render();
};

LocalSendUIController.prototype.syncToolbarSelection = function () {
    var self = this;
    var tab = this.activeTab;
    // Update ToolbarIcon in-place on the 3 fixed buttons without ever toggling Visible,
    // so BMW's toolBar never reorders Send / Settings.
    var desired = [
        ['TB_RECEIVE', tab === 'receive' ? 'tab_receive_active.png' : 'tab_receive.png'],
        ['TB_SEND', tab === 'send' ? 'tab_send_active.png' : 'tab_send.png'],
        ['TB_SETTINGS', tab === 'settings' ? 'tab_settings_active.png' : 'tab_settings.png']
    ];
    var setter = this.setToolbarIcon || (this.ui && typeof this.ui.toolbarIcon === 'function'
        ? function (name, icon) { return self.ui.toolbarIcon(name, icon); }
        : null);
    desired.forEach(function (pair) {
        var name = pair[0];
        var icon = pair[1];
        if (self.toolbarIcons[name] === icon) return;
        self.toolbarIcons[name] = icon;
        if (setter) {
            Promise.resolve(setter(name, icon)).catch(function () {});
        }
    });
};

LocalSendUIController.prototype.switchTab = function (tab) {
    var prev = this.activeTab;
    this.activeTab = tab;
    this.confirmKey = null;
    this.syncToolbarSelection();

    if (tab === 'send') {
        this.refreshListsForSend();
        if (this.connected && this.state && !this.state.active) {
            this.startSendDiscovery();
        }
    } else if (prev === 'send' && this.sendDiscoveryLease && !this.receiveExplicitActive) {
        // Leave Send tab without an explicit Receive session -> go back offline immediately.
        var hasTransfer = !!(this.state && this.state.activeTransfer);
        if (!hasTransfer && this.connected) {
            this.sendDiscoveryLease = false;
            this.client.stopSharing().catch(function () {});
        }
    }

    this.render();
};

LocalSendUIController.prototype.startSendDiscovery = function () {
    var self = this;
    if (!this.connected) return Promise.resolve();
    this.sendDiscoveryLease = true;
    return this.client.startSharing(120, 'oneshot').then(function (resp) {
        if (resp && resp.state) self.state = resp.state;
        self.render();
    }).catch(function (err) {
        self.sendDiscoveryLease = false;
        self.setSendNotice(friendlyError(err));
        self.render();
    });
};

LocalSendUIController.prototype.refreshListsForSend = function () {
    var self = this;
    if (!this.connected) return;
    this.client.listOutbox().then(function (r) {
        self.outboxItems = (r && r.items) || [];
        self.renderMain();
    }).catch(function () {});
    this.client.listInbox().then(function (r) {
        self.inboxItems = (r && r.items) || [];
        self.renderMain();
    }).catch(function () {});
    this.client.listUSB().then(function (r) {
        self.usbDrives = (r && r.usbDrives) || [];
        self.renderMain();
    }).catch(function () {});
};

LocalSendUIController.prototype.closeStatusPopup = function () {
    if (this.statusPopupTimer) {
        clearTimeout(this.statusPopupTimer);
        this.statusPopupTimer = null;
    }
    return this.ui.close('STATUS_POPUP');
};

LocalSendUIController.prototype.showStatusPopup = function (title, msg) {
    var self = this;
    if (!msg || this.popupOpen) return Promise.resolve();
    if (this.statusPopupTimer) {
        clearTimeout(this.statusPopupTimer);
        this.statusPopupTimer = null;
    }
    return Promise.all([
        this.ui.text('ST_POP_TITLE', title || 'Transfer Complete'),
        this.ui.text('ST_POP_BODY', msg),
        this.ui.text('BTN_ST_POP_OK', 'OK')
    ]).then(function () {
        return self.ui.open('STATUS_POPUP');
    }).then(function () {
        self.statusPopupTimer = setTimeout(function () {
            self.statusPopupTimer = null;
            self.ui.close('STATUS_POPUP');
        }, 4000);
        if (self.statusPopupTimer && self.statusPopupTimer.unref) {
            self.statusPopupTimer.unref();
        }
    }).catch(function () {});
};

LocalSendUIController.prototype.setReceiveNotice = function (msg) {
    this.receiveNotice = msg || '';
    this.receiveNoticeUntil = msg ? Date.now() + 6000 : 0;
};

LocalSendUIController.prototype.setSendNotice = function (msg) {
    this.sendNotice = msg || '';
    this.sendNoticeUntil = msg ? Date.now() + 6000 : 0;
};

LocalSendUIController.prototype.armConfirm = function (key) {
    var now = Date.now();
    if (this.confirmKey === key && now < this.confirmUntil) {
        this.confirmKey = null;
        this.confirmUntil = 0;
        return true;
    }
    this.confirmKey = key;
    this.confirmUntil = now + 5000;
    this.render();
    return false;
};

LocalSendUIController.prototype.isConfirmArmed = function (key) {
    return this.confirmKey === key && Date.now() < this.confirmUntil;
};

LocalSendUIController.prototype.handleIncomingStateChange = function (st) {
    var self = this;
    var pend = st && st.pendingIncoming;
    if (pend && pend.transferId && pend.transferId !== this.lastPromptedTransferId) {
        this.lastPromptedTransferId = pend.transferId;
        this.closeStatusPopup();
        this.popupOpen = true;
        this.renderIncomingPopup().then(function () {
            if (self.popupOpen) return self.ui.open('INCOMING_POPUP');
        }).catch(function () {});
    } else if (!pend && this.popupOpen) {
        this.popupOpen = false;
        this.lastPromptedTransferId = null;
        this.ui.close('INCOMING_POPUP');
    }
};

LocalSendUIController.prototype.handleTransferDone = function (ev) {
    if (!ev || !ev.transfer) return;
    var tr = ev.transfer;
    var self = this;
    if (tr.direction === 'in') {
        if (tr.state === 'done') {
            var count = (ev.items && ev.items.length) || tr.filesDone || 1;
            var msg = count === 1
                ? 'Saved ' + (tr.currentFile || 'file') + ' to Received Files'
                : 'Saved ' + count + ' files to Received Files';
            this.setReceiveNotice(msg);
            this.showStatusPopup('File Received', msg);
            this.client.listInbox().then(function (r) {
                self.inboxItems = (r && r.items) || [];
                self.render();
            }).catch(function () {});
        } else if (tr.error) {
            this.setReceiveNotice(friendlyError(tr.error));
        }
    } else if (tr.direction === 'out') {
        if (!this.ownOutboundSend) return;
        this.ownOutboundSend = false;
        if (tr.state === 'done') {
            var outCount = Number(tr.filesDone) || Number(tr.filesTotal) || 1;
            var okMsg = outCount > 1
                ? 'Sent ' + outCount + ' files to ' + (tr.peerAlias || 'device')
                : 'Sent ' + (tr.currentFile || 'file') + ' to ' + (tr.peerAlias || 'device');
            this.setSendNotice(okMsg);
            this.showStatusPopup(outCount > 1 ? 'Files Sent' : 'File Sent', okMsg);
        } else if (tr.state === 'cancelled') {
            this.setSendNotice('Transfer cancelled');
        } else if (tr.error) {
            this.setSendNotice(friendlyError(tr.error));
        }
    }
    this.render();
};

// --- Action Handlers ---

LocalSendUIController.prototype.onToggleReceive = function () {
    var self = this;
    if (!this.connected) {
        this.setReceiveNotice('LocalSend Service is unavailable. Check MGU Store.');
        this.renderMain();
        return Promise.resolve();
    }
    var active = !!(this.state && this.state.active && this.receiveExplicitActive);
    if (active || (this.state && this.state.active && this.state.remainingSec > 0)) {
        this.receiveExplicitActive = false;
        this.sendDiscoveryLease = false;
        return this.client.stopSharing().then(function (r) {
            if (r && r.state) self.state = r.state;
            self.setReceiveNotice('');
            self.render();
        }).catch(function (err) {
            self.setReceiveNotice(friendlyError(err));
            self.render();
        });
    }
    var dur = (this.state && this.state.autoOffSec) || 300;
    this.receiveExplicitActive = true;
    return this.client.startSharing(dur, 'window').then(function (r) {
        if (r && r.state) self.state = r.state;
        self.setReceiveNotice('');
        self.render();
    }).catch(function (err) {
        self.receiveExplicitActive = false;
        self.setReceiveNotice(friendlyError(err));
        self.render();
    });
};

LocalSendUIController.prototype.onRespondIncoming = function (accept) {
    var self = this;
    var pend = this.state && this.state.pendingIncoming;
    this.popupOpen = false;
    this.ui.close('INCOMING_POPUP');
    if (!pend) return Promise.resolve();
    return this.client.respondIncoming(pend.transferId, accept).then(function (r) {
        if (r && r.state) self.state = r.state;
        if (!accept) self.setReceiveNotice('Incoming transfer declined');
        self.render();
    }).catch(function (err) {
        self.setReceiveNotice(friendlyError(err));
        self.render();
    });
};

LocalSendUIController.prototype.onCancelTransfer = function () {
    var self = this;
    if (!this.connected) return Promise.resolve();
    return this.client.cancelTransfer().then(function (r) {
        if (r && r.state) self.state = r.state;
        self.render();
    }).catch(function () {});
};

LocalSendUIController.prototype.onRefreshPeers = function () {
    var self = this;
    if (!this.connected) {
        this.setSendNotice('LocalSend Service is unavailable. Check MGU Store.');
        this.renderMain();
        return Promise.resolve();
    }
    if (!this.state || !this.state.active) {
        return this.startSendDiscovery();
    }
    this.setSendNotice('Searching for nearby devices...');
    this.renderMain();
    return this.client.refreshPeers().then(function (r) {
        if (r && r.state) self.state = r.state;
        self.renderMain();
    }).catch(function (err) {
        self.setSendNotice(friendlyError(err));
        self.renderMain();
    });
};

LocalSendUIController.prototype.onPeerClick = function (idx) {
    var self = this;
    var peers = (this.state && this.state.peers) || [];
    var peer = peers[idx];
    if (!peer) return Promise.resolve();
    if (!this.sendSelection) {
        this.setSendNotice('Select a file from App Files or USB Drive first.');
        this.renderMain();
        return Promise.resolve();
    }
    if (this.state && this.state.activeTransfer) {
        this.setSendNotice('Wait for the current transfer to finish.');
        this.renderMain();
        return Promise.resolve();
    }
    var sel = this.sendSelection;
    this.ownOutboundSend = true;
    this.setSendNotice('Sending ' + sel.name + ' to ' + peer.alias + '...');
    this.renderMain();

    var p;
    if (sel.source === 'outbox') {
        p = this.client.sendOutbox(peer.id, sel.id);
    } else if (sel.source === 'inbox') {
        p = this.client.sendInbox(peer.id, sel.id);
    } else if (sel.source === 'usb') {
        p = this.client.sendUSB(peer.id, sel.drive, sel.relPath);
    } else {
        this.ownOutboundSend = false;
        return Promise.resolve();
    }
    return p.then(function (r) {
        if (r && r.state) self.state = r.state;
        self.renderMain();
    }).catch(function (err) {
        self.ownOutboundSend = false;
        self.setSendNotice(friendlyError(err));
        self.renderMain();
    });
};

// --- Received Files & File Details ---

LocalSendUIController.prototype.openReceivedFiles = function (pickerMode) {
    var self = this;
    this.inboxPickerMode = !!pickerMode;
    this.inboxPage = 0;
    this.confirmKey = null;
    if (!this.connected) {
        this.inboxItems = [];
        this.renderReceivedFiles();
        return this.ui.open('RECEIVED_FILES');
    }
    return this.client.listInbox().then(function (r) {
        self.inboxItems = (r && r.items) || [];
        self.renderReceivedFiles();
        return self.ui.open('RECEIVED_FILES');
    }).catch(function () {
        self.inboxItems = [];
        self.renderReceivedFiles();
        return self.ui.open('RECEIVED_FILES');
    });
};

LocalSendUIController.prototype.onInboxSlotClick = function (idx) {
    var item = this.inboxItems[this.inboxPage * PAGE_SIZE + idx];
    if (!item) return Promise.resolve();

    if (this.inboxPickerMode) {
        this.sendSelection = {
            source: 'inbox',
            id: item.id,
            name: item.fileName,
            size: item.size,
            sourceLabel: 'Received Files'
        };
        this.inboxPickerMode = false;
        this.setSendNotice('');
        this.ui.close('RECEIVED_FILES');
        this.switchTab('send');
        return Promise.resolve();
    }

    this.selectedInboxItem = item;
    this.detailStatus = '';
    this.confirmKey = null;
    this.renderFileDetails();
    return this.ui.open('FILE_DETAILS');
};

LocalSendUIController.prototype.onClearInbox = function () {
    var self = this;
    if (!this.inboxItems.length) return Promise.resolve();
    if (!this.armConfirm('clear_inbox')) return Promise.resolve();
    return this.client.clearInbox().then(function () {
        self.inboxItems = [];
        self.inboxPage = 0;
        self.renderReceivedFiles();
        self.renderMain();
    }).catch(function () {});
};

LocalSendUIController.prototype.onCopyDetailToUSB = function () {
    var self = this;
    var item = this.selectedInboxItem;
    if (!item || !this.connected) return Promise.resolve();
    var drives = (this.state && this.state.usbDrives) || this.usbDrives || [];
    if (!drives.length) {
        this.detailStatus = 'Insert a USB drive first to copy this file.';
        this.renderFileDetails();
        return Promise.resolve();
    }
    var drive = drives[0].name;
    this.detailStatus = 'Copying to ' + drive + '...';
    this.renderFileDetails();
    return this.client.exportInboxToUSB(item.id, drive).then(function (r) {
        var dest = (r && r.destPath) ? r.destPath : (drive + '/LocalSend/' + item.fileName);
        self.detailStatus = 'Copied to ' + dest;
        self.showStatusPopup('Copied to USB Drive', 'Saved ' + item.fileName + ' to ' + drive + '/LocalSend');
        self.renderFileDetails();
    }).catch(function (err) {
        self.detailStatus = friendlyError(err);
        self.renderFileDetails();
    });
};

LocalSendUIController.prototype.onSendDetailFile = function () {
    var item = this.selectedInboxItem;
    if (!item) return Promise.resolve();
    this.sendSelection = {
        source: 'inbox',
        id: item.id,
        name: item.fileName,
        size: item.size,
        sourceLabel: 'Received Files'
    };
    this.setSendNotice('');
    this.ui.close('FILE_DETAILS');
    this.ui.close('RECEIVED_FILES');
    this.switchTab('send');
    return Promise.resolve();
};

LocalSendUIController.prototype.onDeleteDetailFile = function () {
    var self = this;
    var item = this.selectedInboxItem;
    if (!item || !this.connected) return Promise.resolve();
    if (!this.armConfirm('delete_file_' + item.id)) return Promise.resolve();
    return this.client.deleteInbox(item.id).then(function () {
        self.selectedInboxItem = null;
        if (self.sendSelection && self.sendSelection.source === 'inbox' && self.sendSelection.id === item.id) {
            self.sendSelection = null;
        }
        return self.client.listInbox();
    }).then(function (r) {
        self.inboxItems = (r && r.items) || [];
        self.ui.close('FILE_DETAILS');
        self.renderReceivedFiles();
        self.renderMain();
    }).catch(function (err) {
        self.detailStatus = friendlyError(err);
        self.renderFileDetails();
    });
};

// --- Send Pickers (App Files & USB Drive) ---

LocalSendUIController.prototype.openAppPicker = function () {
    var self = this;
    this.appPickPage = 0;
    if (!this.connected) {
        this.outboxItems = [];
        this.renderAppPicker();
        return this.ui.open('PICK_APP_FILES');
    }
    return this.client.listOutbox().then(function (r) {
        self.outboxItems = (r && r.items) || [];
        self.renderAppPicker();
        return self.ui.open('PICK_APP_FILES');
    }).catch(function () {
        self.outboxItems = [];
        self.renderAppPicker();
        return self.ui.open('PICK_APP_FILES');
    });
};

LocalSendUIController.prototype.onAppPickSlotClick = function (idx) {
    var item = this.outboxItems[this.appPickPage * PAGE_SIZE + idx];
    if (!item) return Promise.resolve();
    this.sendSelection = {
        source: 'outbox',
        id: item.id,
        name: item.title || item.fileName,
        size: item.size,
        sourceLabel: 'App Files'
    };
    this.setSendNotice('');
    this.ui.close('PICK_APP_FILES');
    this.renderMain();
    return Promise.resolve();
};

LocalSendUIController.prototype.openUsbPicker = function () {
    var self = this;
    this.usbPage = 0;
    this.usbDrive = null;
    this.usbRelPath = '';
    this.usbEntries = [];
    if (!this.connected) {
        this.usbDrives = [];
        this.renderUsbPicker();
        return this.ui.open('PICK_USB_FILES');
    }
    return this.client.listUSB().then(function (r) {
        self.usbDrives = (r && r.usbDrives) || [];
        if (self.usbDrives.length === 1) {
            return self.browseUsbDir(self.usbDrives[0].name, '').then(function () {
                return self.ui.open('PICK_USB_FILES');
            });
        }
        self.renderUsbPicker();
        return self.ui.open('PICK_USB_FILES');
    }).catch(function () {
        self.usbDrives = [];
        self.renderUsbPicker();
        return self.ui.open('PICK_USB_FILES');
    });
};

LocalSendUIController.prototype.browseUsbDir = function (drive, relPath) {
    var self = this;
    this.usbDrive = drive;
    this.usbRelPath = relPath || '';
    this.usbPage = 0;
    return this.client.browseUSB(drive, this.usbRelPath).then(function (r) {
        self.usbEntries = (r && r.entries) || [];
        self.renderUsbPicker();
    }).catch(function () {
        self.usbEntries = [];
        self.renderUsbPicker();
    });
};

LocalSendUIController.prototype.onUsbUp = function () {
    if (!this.usbDrive) return Promise.resolve();
    if (!this.usbRelPath) {
        if (this.usbDrives.length > 1) {
            this.usbDrive = null;
            this.usbEntries = [];
            this.usbPage = 0;
            this.renderUsbPicker();
        }
        return Promise.resolve();
    }
    var parts = this.usbRelPath.split('/').filter(Boolean);
    parts.pop();
    return this.browseUsbDir(this.usbDrive, parts.join('/'));
};

LocalSendUIController.prototype.onUsbSlotClick = function (idx) {
    if (!this.usbDrive) {
        var drive = this.usbDrives[this.usbPage * PAGE_SIZE + idx];
        if (!drive) return Promise.resolve();
        return this.browseUsbDir(drive.name, '');
    }
    var entry = this.usbEntries[this.usbPage * PAGE_SIZE + idx];
    if (!entry) return Promise.resolve();
    if (entry.isDir) {
        return this.browseUsbDir(this.usbDrive, entry.relPath);
    }
    this.sendSelection = {
        source: 'usb',
        drive: this.usbDrive,
        relPath: entry.relPath,
        name: entry.name,
        size: entry.size,
        sourceLabel: 'USB (' + this.usbDrive + ')'
    };
    this.setSendNotice('');
    this.ui.close('PICK_USB_FILES');
    this.renderMain();
    return Promise.resolve();
};

// --- Settings & About ---

LocalSendUIController.prototype.onNewRandomName = function () {
    var self = this;
    if (!this.connected) return Promise.resolve();
    return this.client.newRandomName().then(function (r) {
        if (r && r.state) self.state = r.state;
        self.render();
    }).catch(function () {});
};

LocalSendUIController.prototype.onCycleTimer = function () {
    var self = this;
    if (!this.connected) return Promise.resolve();
    var cur = (this.state && this.state.autoOffSec) || 300;
    var idx = TIMER_CHOICES.indexOf(cur);
    var next = TIMER_CHOICES[(idx + 1) % TIMER_CHOICES.length];
    return this.client.setSettings({ autoOffSec: next }).then(function (r) {
        if (r && r.state) self.state = r.state;
        self.render();
    }).catch(function () {});
};

LocalSendUIController.prototype.onToggleAutoAccept = function () {
    var self = this;
    if (!this.connected) return Promise.resolve();
    var next = !(this.state && this.state.autoAcceptTrusted);
    return this.client.setSettings({ autoAcceptTrusted: next }).then(function (r) {
        if (r && r.state) self.state = r.state;
        self.render();
    }).catch(function () {});
};

LocalSendUIController.prototype.openTrustedDevices = function () {
    this.confirmKey = null;
    this.renderTrustedDevices();
    return this.ui.open('TRUSTED_DEVICES');
};

LocalSendUIController.prototype.onForgetTrustedSlot = function (idx) {
    var self = this;
    var list = (this.state && this.state.trusted) || [];
    var dev = list[idx];
    if (!dev || !this.connected) return Promise.resolve();
    if (!this.armConfirm('forget_' + dev.fingerprint)) return Promise.resolve();
    return this.client.forgetTrusted(dev.fingerprint).then(function (r) {
        if (r && r.state) self.state = r.state;
        self.renderTrustedDevices();
        self.renderMain();
    }).catch(function () {});
};

LocalSendUIController.prototype.onClearAllStorage = function () {
    var self = this;
    if (!this.connected) return Promise.resolve();
    var st = this.state && this.state.storage;
    if (!st || (st.inboxCount === 0 && st.outboxCount === 0)) return Promise.resolve();
    if (!this.armConfirm('clear_all')) return Promise.resolve();
    return this.client.clearAll('all').then(function (r) {
        if (r && r.state) self.state = r.state;
        self.inboxItems = [];
        self.outboxItems = [];
        if (self.sendSelection && self.sendSelection.source !== 'usb') {
            self.sendSelection = null;
        }
        self.showStatusPopup('Storage Cleared', 'All received and queued files have been removed.');
        self.render();
    }).catch(function () {});
};

LocalSendUIController.prototype.openAbout = function () {
    var self = this;
    return Promise.resolve(this.renderAbout()).then(function () {
        return self.ui.open('ABOUT');
    });
};

LocalSendUIController.prototype.onVehicleSleep = function () {
    this.receiveExplicitActive = false;
    this.sendDiscoveryLease = false;
    if (this.statusPopupTimer) {
        clearTimeout(this.statusPopupTimer);
        this.statusPopupTimer = null;
    }
    if (this.connected && this.state && this.state.active) {
        this.client.stopSharing().catch(function () {});
    }
};

// --- Rendering ---

LocalSendUIController.prototype.render = function () {
    this.renderMain();
    if (this.popupOpen) this.renderIncomingPopup();
    if (this.ui.isVisible && this.ui.isVisible('RECEIVED_FILES')) this.renderReceivedFiles();
    if (this.ui.isVisible && this.ui.isVisible('FILE_DETAILS')) this.renderFileDetails();
    if (this.ui.isVisible && this.ui.isVisible('PICK_APP_FILES')) this.renderAppPicker();
    if (this.ui.isVisible && this.ui.isVisible('PICK_USB_FILES')) this.renderUsbPicker();
    if (this.ui.isVisible && this.ui.isVisible('TRUSTED_DEVICES')) this.renderTrustedDevices();
    if (this.ui.isVisible && this.ui.isVisible('ABOUT')) this.renderAbout();
};

LocalSendUIController.prototype.renderMain = function () {
    var ui = this.ui;
    var st = this.state;
    var tab = this.activeTab;

    // Titlebar reflects the active section
    var titleSuffix = tab === 'send' ? 'Send' : (tab === 'settings' ? 'Settings' : 'Receive');
    ui.text('MAIN_TITLE', 'MGU LocalSend - ' + titleSuffix);

    var showRcv = tab === 'receive';
    var showSnd = tab === 'send';
    var showSet = tab === 'settings';

    // --- 1. RECEIVE PANE ---
    ui.visible('RCV_HDR', showRcv);
    ui.visible('RCV_STATUS', showRcv);
    ui.visible('RCV_HINT', showRcv);
    ui.visible('BTN_TOGGLE_RCV', showRcv);
    ui.visible('BTN_RECEIVED_FILES', showRcv);

    var rcvNotice = Date.now() < this.receiveNoticeUntil ? this.receiveNotice : '';
    var tr = st && st.activeTransfer;
    var incomingTr = tr && tr.direction === 'in' ? tr : null;
    var pend = st && st.pendingIncoming;

    if (showRcv) {
        ui.text('RCV_HDR', 'Receive');
        if (!this.connected || !st) {
            ui.text('RCV_STATUS', 'Service unavailable');
            ui.text('RCV_HINT', 'Install or restart LocalSend Service in MGU Store to share files.');
            ui.cells('BTN_TOGGLE_RCV', 0, { Text1stRow: 'Start Receiving', Text2ndRow: 'Service unavailable' });
            ui.visible('BTN_OPEN_INCOMING', false);
            ui.visible('BTN_CANCEL_RCV', false);
            ui.cells('BTN_RECEIVED_FILES', 0, { Text1stRow: 'Received Files', Text2ndRow: 'Unavailable' });
        } else {
            var alias = st.alias || 'My BMW';
            var timerStr = formatTimerLabel(st.autoOffSec || 300);
            var isDiscoverable = !!(st.active && (this.receiveExplicitActive || st.remainingSec > 0));

            if (isDiscoverable) {
                var cd = st.remainingSec > 0 ? ' (' + formatCountdown(st.remainingSec) + ' left)' : '';
                ui.text('RCV_STATUS', 'Discoverable' + cd + '  -  Car name: ' + alias);
                if (incomingTr) {
                    ui.text('RCV_HINT', 'Receiving ' + (incomingTr.currentFile || 'file') + ' from ' +
                        (incomingTr.peerAlias || 'device') + ' (' + (incomingTr.percent || 0) + '%)');
                } else if (rcvNotice) {
                    ui.text('RCV_HINT', rcvNotice);
                } else {
                    ui.text('RCV_HINT', 'Open LocalSend on your phone or laptop on car Wi-Fi and choose ' + alias + '.');
                }
                ui.cells('BTN_TOGGLE_RCV', 0, { Text1stRow: 'Stop Receiving', Text2ndRow: 'Go offline now' });
            } else {
                ui.text('RCV_STATUS', 'Offline  -  Car name: ' + alias);
                if (rcvNotice) {
                    ui.text('RCV_HINT', rcvNotice);
                } else {
                    ui.text('RCV_HINT', 'Turn on receiving when ready to accept files. Turns off automatically after ' + timerStr + '.');
                }
                ui.cells('BTN_TOGGLE_RCV', 0, { Text1stRow: 'Start Receiving', Text2ndRow: 'Discoverable for ' + timerStr });
            }

            ui.visible('BTN_OPEN_INCOMING', !!pend);
            if (pend) {
                var fc = pend.totalFiles || 1;
                ui.cells('BTN_OPEN_INCOMING', 0, {
                    Text1stRow: 'Incoming Transfer from ' + (pend.senderAlias || 'Device'),
                    Text2ndRow: fc + (fc === 1 ? ' file' : ' files') + ' (' + formatBytes(pend.totalBytes) + ') - Open'
                });
            }

            ui.visible('BTN_CANCEL_RCV', !!incomingTr);

            var inCount = (st.storage && st.storage.inboxCount) || 0;
            var inBytes = (st.storage && st.storage.inboxBytes) || 0;
            ui.cells('BTN_RECEIVED_FILES', 0, {
                Text1stRow: 'Received Files',
                Text2ndRow: inCount > 0
                    ? inCount + (inCount === 1 ? ' file' : ' files') + ' - ' + formatBytes(inBytes)
                    : 'No received files yet'
            });
        }
    } else {
        ui.visible('BTN_OPEN_INCOMING', false);
        ui.visible('BTN_CANCEL_RCV', false);
    }

    // --- 2. SEND PANE ---
    ui.visible('SND_SEL_HDR', showSnd);
    ui.visible('BTN_PICK_APP', showSnd);
    ui.visible('BTN_PICK_USB', showSnd);
    ui.visible('SND_SEP', showSnd);
    ui.visible('SND_DEV_HDR', showSnd);
    ui.visible('BTN_SND_REFRESH', showSnd);

    var sndNotice = Date.now() < this.sendNoticeUntil ? this.sendNotice : '';
    var outgoingTr = tr && tr.direction === 'out' ? tr : null;

    if (showSnd) {
        ui.text('SND_SEL_HDR', 'Selection');

        ui.visible('SND_SELECTED', !!this.sendSelection);
        if (this.sendSelection) {
            ui.text('SND_SELECTED', 'Selected: ' + this.sendSelection.name +
                ' (' + formatBytes(this.sendSelection.size) + ' - ' + this.sendSelection.sourceLabel + ')');
        }

        var outCount = (st && st.storage && st.storage.outboxCount) || this.outboxItems.length || 0;
        ui.cells('BTN_PICK_APP', 0, {
            Text1stRow: 'Select from App Files',
            Text2ndRow: outCount > 0
                ? outCount + (outCount === 1 ? ' file ready' : ' files ready')
                : 'No app files queued'
        });

        var drives = (st && st.usbDrives) || this.usbDrives || [];
        ui.cells('BTN_PICK_USB', 0, {
            Text1stRow: 'Select from USB Drive',
            Text2ndRow: drives.length > 0
                ? (drives.length === 1 ? 'Browse ' + drives[0].name : drives.length + ' USB drives connected')
                : 'No USB drive inserted'
        });

        var rcvCount = (st && st.storage && st.storage.inboxCount) || this.inboxItems.length || 0;
        ui.visible('BTN_PICK_RCV', rcvCount > 0);
        if (rcvCount > 0) {
            ui.cells('BTN_PICK_RCV', 0, {
                Text1stRow: 'Select from Received Files',
                Text2ndRow: rcvCount + (rcvCount === 1 ? ' file available' : ' files available')
            });
        }

        var peers = (st && st.peers) || [];
        ui.text('SND_DEV_HDR', peers.length > 0 ? 'Nearby Devices (' + peers.length + ' found)' : 'Nearby Devices');

        var statusLine = '';
        if (outgoingTr) {
            if (outgoingTr.state === 'cancelled') {
                statusLine = 'Cancelling transfer...';
            } else if (outgoingTr.state === 'waiting') {
                statusLine = 'Waiting for ' + (outgoingTr.peerAlias || 'device') + ' to accept...';
            } else {
                statusLine = 'Sending ' + (outgoingTr.currentFile || 'file') + ' to ' +
                    (outgoingTr.peerAlias || 'device') + ' (' + (outgoingTr.percent || 0) + '%)';
            }
        } else if (sndNotice) {
            statusLine = sndNotice;
        }
        ui.visible('SND_TR_STATUS', !!statusLine);
        if (statusLine) ui.text('SND_TR_STATUS', statusLine);
        ui.visible('BTN_SND_CANCEL', !!outgoingTr);

        ui.visible('SND_PEER_EMPTY', peers.length === 0);
        if (peers.length === 0) {
            ui.text('SND_PEER_EMPTY', !this.connected
                ? 'LocalSend Service is unavailable.'
                : 'No nearby devices found. Open LocalSend on your phone or laptop on car Wi-Fi.');
        }

        for (var i = 0; i < PEER_SLOTS; i++) {
            var p = peers[i];
            ui.visible('SND_PEER_' + i, !!p);
            if (p) {
                var sub = peerSubtitle(p);
                var actionHint = this.sendSelection
                    ? 'Tap to send ' + this.sendSelection.name
                    : 'Select a file above first';
                ui.cells('SND_PEER_' + i, 0, {
                    Text1stRow: p.alias || p.ip,
                    Text2ndRow: sub + '  -  ' + actionHint
                });
            }
        }
    } else {
        ui.visible('SND_SELECTED', false);
        ui.visible('BTN_PICK_RCV', false);
        ui.visible('SND_TR_STATUS', false);
        ui.visible('BTN_SND_CANCEL', false);
        ui.visible('SND_PEER_EMPTY', false);
        for (var j = 0; j < PEER_SLOTS; j++) ui.visible('SND_PEER_' + j, false);
    }

    // --- 3. SETTINGS PANE ---
    ui.visible('SET_HDR', showSet);
    ui.visible('SET_NAME', showSet);
    ui.visible('SET_TIMER', showSet);
    ui.visible('SET_AUTO_ACCEPT', showSet);
    ui.visible('SET_TRUSTED', showSet);
    ui.visible('SET_STORAGE', showSet);
    ui.visible('SET_ABOUT', showSet);

    if (showSet) {
        ui.text('SET_HDR', 'Settings');
        var curAlias = (st && st.alias) || 'Unavailable';
        var curTimer = formatTimerLabel((st && st.autoOffSec) || 300);
        var autoAcc = !!(st && st.autoAcceptTrusted);
        var trustedCount = (st && st.trusted && st.trusted.length) || 0;
        var usedB = (st && st.storage && st.storage.usedBytes) || 0;
        var maxB = (st && st.storage && st.storage.maxSpoolBytes) || (200 * 1024 * 1024);

        ui.cells('SET_NAME', 0, {
            Text1stRow: 'Car Name',
            Text2ndRow: curAlias + '  -  Tap for a new random name'
        });
        ui.cells('SET_TIMER', 0, {
            Text1stRow: 'Auto-Off Timer',
            Text2ndRow: curTimer + '  -  Tap to change (3 / 5 / 10 min)'
        });
        ui.cells('SET_AUTO_ACCEPT', 0, {
            Text1stRow: 'Auto-Accept Trusted Devices',
            Text2ndRow: autoAcc ? 'On  -  Trusted devices while receiving' : 'Off  -  Always ask before saving'
        });
        ui.cells('SET_TRUSTED', 0, {
            Text1stRow: 'Trusted Devices',
            Text2ndRow: trustedCount > 0 ? trustedCount + (trustedCount === 1 ? ' device' : ' devices') : 'None'
        });
        ui.cells('SET_STORAGE', 0, {
            Text1stRow: this.isConfirmArmed('clear_all') ? 'Confirm Clear Saved Files' : 'Saved Files Storage',
            Text2ndRow: this.isConfirmArmed('clear_all')
                ? 'Press again to remove all received and queued files'
                : formatBytes(usedB) + ' of ' + formatBytes(maxB) + ' used  -  Press twice to clear'
        });
        ui.cells('SET_ABOUT', 0, {
            Text1stRow: 'About',
            Text2ndRow: 'MGU LocalSend v' + this.appVersion + '  -  Protocol and open-source credits'
        });
    }
};

LocalSendUIController.prototype.renderIncomingPopup = function () {
    var pend = this.state && this.state.pendingIncoming;
    if (!pend) return Promise.resolve();
    var files = pend.files || [];
    var names = files.slice(0, 2).map(function (f) { return f.fileName; }).join(', ');
    if (files.length > 2) names += ' +' + (files.length - 2) + ' more';
    var count = pend.totalFiles || files.length || 1;
    var body = (pend.senderAlias || 'A nearby device') + ' wants to send ' +
        count + (count === 1 ? ' file' : ' files') + ' (' + formatBytes(pend.totalBytes) + ')' +
        (names ? ': ' + names : '');
    return Promise.all([
        this.ui.text('POP_TITLE', 'Incoming Transfer'),
        this.ui.text('POP_BODY', body),
        this.ui.text('BTN_POP_ACCEPT', 'Accept Transfer'),
        this.ui.text('BTN_POP_DECLINE', 'Decline')
    ]);
};

LocalSendUIController.prototype.renderReceivedFiles = function () {
    var ui = this.ui;
    var list = this.inboxItems || [];
    var total = list.length;
    var start = this.inboxPage * PAGE_SIZE;

    ui.text('RECEIVED_FILES_TITLE', this.inboxPickerMode ? 'Select Received File' : 'Received Files');
    if (total === 0) {
        ui.text('INBOX_HDR', 'No received files yet.');
    } else if (this.inboxPickerMode) {
        ui.text('INBOX_HDR', total + (total === 1 ? ' file' : ' files') + '  -  Select a file to send');
    } else {
        ui.text('INBOX_HDR', total + (total === 1 ? ' file' : ' files') + '  -  Select a file for details');
    }

    for (var i = 0; i < PAGE_SIZE; i++) {
        var item = list[start + i];
        ui.visible('INBOX_SLOT_' + i, !!item);
        if (item) {
            var from = item.senderAlias ? 'From ' + item.senderAlias : 'Received file';
            ui.cells('INBOX_SLOT_' + i, 0, {
                Text1stRow: item.fileName,
                Text2ndRow: formatBytes(item.size) + '  -  ' + from
            });
        }
    }
    ui.visible('INBOX_PREV', this.inboxPage > 0);
    ui.visible('INBOX_NEXT', start + PAGE_SIZE < total);
    ui.visible('BTN_CLEAR_INBOX', !this.inboxPickerMode && total > 0);
    if (!this.inboxPickerMode && total > 0) {
        ui.text('BTN_CLEAR_INBOX', this.isConfirmArmed('clear_inbox')
            ? 'Confirm Clear All Received Files'
            : 'Clear All Received Files');
    }
};

LocalSendUIController.prototype.renderFileDetails = function () {
    var ui = this.ui;
    var item = this.selectedInboxItem;
    if (!item) return;

    var from = item.senderAlias ? 'From ' + item.senderAlias : 'Received over car Wi-Fi';
    var storedAt = item.storedPath || ('/var/opt/mgu-localsend/inbox/' + (item.storedRel || item.fileName));
    ui.text('DET_NAME', item.fileName);
    ui.text('DET_META', formatBytes(item.size) + '  -  ' + from + '\nStored in: ' + storedAt);

    ui.visible('DET_STATUS', !!this.detailStatus);
    if (this.detailStatus) ui.text('DET_STATUS', this.detailStatus);

    var drives = (this.state && this.state.usbDrives) || this.usbDrives || [];
    ui.cells('BTN_DET_USB', 0, {
        Text1stRow: 'Copy to USB Drive',
        Text2ndRow: drives.length > 0
            ? 'Save to ' + drives[0].name + '/LocalSend'
            : 'Insert a USB drive first'
    });
    ui.cells('BTN_DET_SEND', 0, {
        Text1stRow: 'Send to Device',
        Text2ndRow: 'Select this file and choose a nearby device'
    });
    var armed = this.isConfirmArmed('delete_file_' + item.id);
    ui.cells('BTN_DET_DELETE', 0, {
        Text1stRow: armed ? 'Confirm Delete File' : 'Delete File',
        Text2ndRow: armed ? 'Press again to permanently remove' : 'Press twice to remove from car'
    });
};

LocalSendUIController.prototype.renderAppPicker = function () {
    var ui = this.ui;
    var list = this.outboxItems || [];
    var total = list.length;
    var start = this.appPickPage * PAGE_SIZE;

    ui.text('PAPP_HDR', total > 0
        ? total + (total === 1 ? ' app file ready' : ' app files ready') + '  -  Select a file to send'
        : 'No files queued by car apps yet.');
    for (var i = 0; i < PAGE_SIZE; i++) {
        var item = list[start + i];
        ui.visible('PAPP_SLOT_' + i, !!item);
        if (item) {
            ui.cells('PAPP_SLOT_' + i, 0, {
                Text1stRow: item.title || item.fileName,
                Text2ndRow: formatBytes(item.size) + (item.sourceApp ? '  -  ' + item.sourceApp : '')
            });
        }
    }
    ui.visible('PAPP_PREV', this.appPickPage > 0);
    ui.visible('PAPP_NEXT', start + PAGE_SIZE < total);
};

LocalSendUIController.prototype.renderUsbPicker = function () {
    var ui = this.ui;
    var start = this.usbPage * PAGE_SIZE;

    if (!this.usbDrive) {
        var drives = this.usbDrives || [];
        ui.text('PUSB_HDR', drives.length > 0 ? 'Choose a USB Drive' : 'No USB drive detected. Insert a USB drive and reopen.');
        ui.visible('PUSB_UP', false);
        for (var d = 0; d < PAGE_SIZE; d++) {
            var drv = drives[start + d];
            ui.visible('PUSB_SLOT_' + d, !!drv);
            if (drv) {
                ui.cells('PUSB_SLOT_' + d, 0, {
                    Text1stRow: drv.name,
                    Text2ndRow: drv.freeBytes ? formatBytes(drv.freeBytes) + ' free' : 'USB Drive'
                });
            }
        }
        ui.visible('PUSB_PREV', this.usbPage > 0);
        ui.visible('PUSB_NEXT', start + PAGE_SIZE < drives.length);
        return;
    }

    var entries = this.usbEntries || [];
    var loc = this.usbRelPath ? (this.usbDrive + '/' + this.usbRelPath) : this.usbDrive;
    ui.text('PUSB_HDR', entries.length > 0 ? loc : (loc + '  -  Empty folder'));
    ui.visible('PUSB_UP', !!(this.usbRelPath || this.usbDrives.length > 1));
    for (var i = 0; i < PAGE_SIZE; i++) {
        var ent = entries[start + i];
        ui.visible('PUSB_SLOT_' + i, !!ent);
        if (ent) {
            ui.cells('PUSB_SLOT_' + i, 0, {
                Text1stRow: ent.isDir ? '[Folder] ' + ent.name : ent.name,
                Text2ndRow: ent.isDir ? 'Open folder' : formatBytes(ent.size)
            });
        }
    }
    ui.visible('PUSB_PREV', this.usbPage > 0);
    ui.visible('PUSB_NEXT', start + PAGE_SIZE < entries.length);
};

LocalSendUIController.prototype.renderTrustedDevices = function () {
    var ui = this.ui;
    var list = (this.state && this.state.trusted) || [];
    ui.text('TR_HDR', list.length > 0
        ? 'Devices trusted after you accepted a transfer. Press twice to remove.'
        : 'No trusted devices yet. Accept a transfer once to trust a device.');
    for (var i = 0; i < TRUSTED_SLOTS; i++) {
        var dev = list[i];
        ui.visible('TR_SLOT_' + i, !!dev);
        if (dev) {
            var armed = this.isConfirmArmed('forget_' + dev.fingerprint);
            ui.cells('TR_SLOT_' + i, 0, {
                Text1stRow: armed ? 'Confirm Remove ' + (dev.alias || 'Device') : (dev.alias || 'Trusted Device'),
                Text2ndRow: armed ? 'Press again to remove from trusted list' : (dev.deviceModel || 'Press twice to remove')
            });
        }
    }
};

LocalSendUIController.prototype.renderAbout = function () {
    var ui = this.ui;
    var protoVer = (this.state && this.state.protocolVersion) || '2.2';
    var lines = [
        'MGU LocalSend - Version ' + this.appVersion,
        'LocalSend Protocol: v' + protoVer + ' compatible',
        '',
        'Unofficial open-source LocalSend client for BMW iDrive. Not affiliated with or endorsed by LocalSend.',
        '',
        'Open-Source Credits:',
        '- localgo (bethropolis/localgo) - MIT License',
        '  LocalSend protocol, discovery, and transfer library.',
        '',
        '- idrive7-apps kit (cauliflowermossgrape/idrive7-apps) - MIT License',
        '  BMW iDrive 7 app runtime and build tools.',
        '',
        '- LocalSend Protocol Specification (localsend/protocol) - Apache-2.0 License',
        '',
        'Source Code:',
        'github.com/chyiz/mgu-localsend (GPL-3.0)'
    ];
    return ui.text('ABT_BODY', lines.join('\n'));
};

module.exports = {
    LocalSendUIController: LocalSendUIController,
    formatBytes: formatBytes,
    formatCountdown: formatCountdown,
    friendlyError: friendlyError
};
