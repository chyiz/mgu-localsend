'use strict';
/**
 * ui_controller.js - Native BMW iDrive 7 split-screen controller core for MGU LocalSend.
 *
 * Layout:
 *   - MAIN (LT_State_Wide_Player) + MAIN_TOOLBAR (native vertical control rail: Receive / Send / Settings)
 *   - INCOMING_POPUP (LT_State_PopupSmall) for modal Accept Once / Accept & Trust / Decline
 *   - STATUS_POPUP (LT_State_PopupSmall) for completion feedback with OK button + auto-close
 *   - LT_State_Wide drill-down screens: RECEIVED_FILES, FILE_DETAILS, PICK_USB_FILES,
 *     TRUSTED_DEVICES, DIAGNOSTICS, ABOUT
 *
 * Per-view action handlers and renderers live in ./lib/views/{receive,send,files,settings,diagnostics}.js.
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var LocalFileStore = require('./local_files').LocalFileStore;
var meetsMinVersion = require('./mgu_localsend_client').meetsMinVersion;
var helpers = require('./lib/ui_helpers');

var receiveView = require('./lib/views/receive');
var sendView = require('./lib/views/send');
var filesView = require('./lib/views/files');
var settingsView = require('./lib/views/settings');
var diagnosticsView = require('./lib/views/diagnostics');

var MIN_DAEMON_VERSION = '0.3.0';
var MIN_DAEMON_API = 1;
var PAGE_SIZE = helpers.PAGE_SIZE;
var PEER_SLOTS = helpers.PEER_SLOTS;
var TRUSTED_SLOTS = helpers.TRUSTED_SLOTS;
var TIMER_CHOICES = helpers.TIMER_CHOICES;

var APP_SCREENS = [
    'MAIN',
    'RECEIVED_FILES',
    'FILE_DETAILS',
    'PICK_USB_FILES',
    'TRUSTED_DEVICES',
    'DIAGNOSTICS',
    'ABOUT',
    'INCOMING_POPUP',
    'STATUS_POPUP'
];

function LocalSendUIController(opts) {
    opts = opts || {};
    this.ui = opts.ui;
    this.client = opts.client;
    this.settings = opts.settings || null;
    this.dataDir = opts.dataDir || '';
    this.tmpDir = opts.tmpDir || '/tmp';
    this.autoOffSecFallback = 300;
    this.files = opts.fileStore || new LocalFileStore({
        dataDir: opts.dataDir,
        usbRoot: opts.usbRoot || '/media'
    });
    this.log = opts.log || { info: function () {}, warn: function () {}, error: function () {} };
    this.appVersion = opts.version ? String(opts.version) : '';
    this._diagLogTempPath = '';
    this.setToolbarIcon = opts.setToolbarIcon || null;
    this.toolbarIcons = {
        TB_RECEIVE: 'tab_receive_active.png',
        TB_SEND: 'tab_send.png',
        TB_SETTINGS: 'tab_settings.png'
    };

    this.connected = false;
    this.state = null;
    this.activeTab = 'receive'; // 'receive' | 'send' | 'settings'
    this.receiveExplicitActive = false;
    this.receiveExpiresAtMs = 0;
    this.sendDiscoveryLease = false;
    this.ownOutboundSend = false;
    this._usbCopyBusy = false;
    this._bgTimer = null;

    // Temporary inline notices
    this.receiveNotice = '';
    this.receiveNoticeUntil = 0;
    this.sendNotice = '';
    this.sendNoticeUntil = 0;
    this.detailStatus = '';
    this.diagNotice = '';
    this.diagSnapshot = null;

    // Pending incoming popup & status popup tracking
    this.lastPromptedTransferId = null;
    this.popupOpen = false;
    this.statusPopupTimer = null;

    // Send selection: { path, name, size, sourceLabel }
    this.sendSelection = null;

    // Local received files & USB browsing state
    this.inboxItems = [];
    this.inboxTotalBytes = 0;
    this.inboxPage = 0;
    this.inboxPickerMode = false;
    this.selectedInboxItem = null;

    this.usbDrives = [];
    this.usbDrive = null;
    this.usbRelPath = '';
    this.usbEntries = [];
    this.usbPage = 0;

    // Two-tap confirmations (expire after 5s)
    this.confirmKey = null;
    this.confirmUntil = 0;
}

LocalSendUIController.prototype.getAutoOffSec = function () {
    var val = this.settings && typeof this.settings.get === 'function'
        ? Number(this.settings.get('autoOffSec'))
        : this.autoOffSecFallback;
    return TIMER_CHOICES.indexOf(val) >= 0 ? val : 300;
};

LocalSendUIController.prototype.setAutoOffSec = function (sec) {
    var val = TIMER_CHOICES.indexOf(sec) >= 0 ? sec : 300;
    this.autoOffSecFallback = val;
    if (this.settings && typeof this.settings.set === 'function') {
        this.settings.set('autoOffSec', val);
    }
};

LocalSendUIController.prototype.refreshLocalStorage = function () {
    var snap = this.files.listReceived();
    this.inboxItems = snap.items;
    this.inboxTotalBytes = snap.totalBytes;
};

LocalSendUIController.prototype.refreshUsbDrives = function () {
    this.usbDrives = this.files.listUsbDrives();
};

LocalSendUIController.prototype.isDaemonIncompatible = function () {
    if (!this.connected || !this.state) return false;
    if (typeof this.state.apiVersion === 'number') {
        return this.state.apiVersion < MIN_DAEMON_API;
    }
    return !meetsMinVersion(this.state.version, MIN_DAEMON_VERSION);
};

LocalSendUIController.prototype.hasActiveSession = function () {
    if (this.receiveExplicitActive || this.sendDiscoveryLease) return true;
    var st = this.state;
    if (!st) return false;
    if ((st.receiving || st.draining) && st.receiveOwner === 'self') return true;
    if (st.discovering) return true;
    return false;
};

LocalSendUIController.prototype._syncReceiveCountdown = function (st) {
    if (st && st.receiving && st.receiveOwner === 'self' && st.remainingSec > 0) {
        this.receiveExpiresAtMs = Date.now() + Number(st.remainingSec) * 1000;
    } else {
        this.receiveExpiresAtMs = 0;
    }
};

LocalSendUIController.prototype.getRemainingReceiveSec = function () {
    var st = this.state;
    if (!st || !st.receiving || st.receiveOwner !== 'self') return 0;
    if (this.receiveExpiresAtMs > 0) {
        return Math.max(0, Math.ceil((this.receiveExpiresAtMs - Date.now()) / 1000));
    }
    return Math.max(0, Number(st.remainingSec) || 0);
};

LocalSendUIController.prototype.isAnyScreenVisible = function () {
    if (!this.ui || typeof this.ui.isVisible !== 'function') return true;
    for (var i = 0; i < APP_SCREENS.length; i++) {
        if (this.ui.isVisible(APP_SCREENS[i])) return true;
    }
    return false;
};

LocalSendUIController.prototype.init = function () {
    var self = this;
    var ui = this.ui;

    this._sweepStaleDiagLogs();
    this.log.info('localsend started' + (this.appVersion ? (' v' + this.appVersion) : '') + ' dataDir=' + (this.dataDir || '(none)'));
    this.refreshLocalStorage();
    this.refreshUsbDrives();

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

    // Incoming Transfer native BMW modal popup (3-button: Accept Once, Accept & Trust, Decline)
    ui.onClick('BTN_POP_ACCEPT_ONCE', function () { return self.onRespondIncoming(true, false); });
    ui.onClick('BTN_POP_ACCEPT_TRUST', function () { return self.onRespondIncoming(true, true); });
    ui.onClick('BTN_POP_DECLINE', function () { return self.onRespondIncoming(false, false); });

    // Completion / Status native BMW popup
    ui.onClick('BTN_ST_POP_OK', function () { return self.closeStatusPopup(); });

    // Send tab actions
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
    ui.onClick('SET_DIAG', function () { return self.openDiagnostics(); });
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

    // Session Diagnostics sub-screen
    ui.onClick('BTN_DIAG_REFRESH', function () { return self.refreshDiagnostics(); });
    ui.onClick('BTN_DIAG_LOG', function () { return self.onToggleDebugLog(); });
    ui.onClick('BTN_DIAG_SEND_LOG', function () { return self.onSendDiagnosticLog(); });
    ui.onClick('BTN_DIAG_RESET', function () { return self.onForceResetSession(); });

    // Visibility listener: release idle sessions when user leaves MGU LocalSend (e.g. for Navigation),
    // while allowing an in-flight inbound transfer to finish cleanly in the background (ifIdle: true).
    if (typeof ui.onVisible === 'function') {
        ui.onVisible(function (stateName, on) {
            if (on) {
                if (self._bgTimer) {
                    clearTimeout(self._bgTimer);
                    self._bgTimer = null;
                }
                if (stateName === 'MAIN') {
                    self.refreshLocalStorage();
                }
                if (self.activeTab === 'send' && self.connected && !self.isDaemonIncompatible() && !self.sendDiscoveryLease) {
                    self.startSendDiscovery();
                }
                self.render();
                return;
            }
            if (self._bgTimer) clearTimeout(self._bgTimer);
            self._bgTimer = setTimeout(function () {
                self._bgTimer = null;
                if (!self.isAnyScreenVisible()) {
                    self.onAppBackgrounded();
                }
            }, 200);
            if (self._bgTimer && self._bgTimer.unref) self._bgTimer.unref();
        });
    }

    // Client event subscriptions
    this.client.on('connected', function () {
        self.connected = true;
        self.log.info('Connected to LocalSend daemon');
        self.render();
    });
    this.client.on('disconnected', function () {
        self.connected = false;
        self.receiveExplicitActive = false;
        self.receiveExpiresAtMs = 0;
        self.sendDiscoveryLease = false;
        self.ownOutboundSend = false;
        self.log.warn('Disconnected from LocalSend daemon');
        self.render();
    });
    this.client.on('socketError', function (err) {
        self.log.warn('LocalSend socket error: ' + (err && err.message || err));
    });
    this.client.on('state', function (st) {
        self.connected = true;
        self.state = st;
        self._syncReceiveCountdown(st);
        if (!st || (!st.receiving && !st.draining)) {
            self.receiveExplicitActive = false;
        }
        if (!st || !st.discovering) {
            self.sendDiscoveryLease = false;
        }
        self.handleIncomingStateChange(st);
        self.render();
    });
    this.client.on('transfer_done', function (ev) {
        self.handleTransferDone(ev);
    });
    this.client.on('receive_revoked', function (ev) {
        self.receiveExplicitActive = false;
        self.receiveExpiresAtMs = 0;
        if (self.state) {
            self.state = Object.assign({}, self.state, {
                receiving: false,
                draining: false,
                receiveOwner: (ev && ev.reason === 'preempted') ? 'other' : 'none',
                remainingSec: 0,
                pendingIncoming: null
            });
        }
        if (self.popupOpen) {
            self.popupOpen = false;
            self.lastPromptedTransferId = null;
            self.ui.close('INCOMING_POPUP');
        }
        if (ev && ev.reason === 'preempted') {
            self.setReceiveNotice('Receiving switched to another app.');
        } else {
            self.setReceiveNotice('Receiving session ended.');
        }
        self.render();
    });

    this.syncToolbarSelection();
    this.render();
};

LocalSendUIController.prototype.onAppBackgrounded = function () {
    if (this.popupOpen) {
        this.popupOpen = false;
        this.lastPromptedTransferId = null;
        this.ui.close('INCOMING_POPUP');
    }
    this.closeStatusPopup();
    if (!this.connected) return Promise.resolve();

    var tasks = [];
    var hasOut = !!(this.state && this.state.activeTransfer && this.state.activeTransfer.direction === 'out');
    if (this.sendDiscoveryLease && !hasOut) {
        this.sendDiscoveryLease = false;
        tasks.push(this.client.stopDiscovery().catch(function () {}));
    }
    var ownsRcv = !!(this.state && this.state.receiving && this.state.receiveOwner === 'self');
    if (ownsRcv || this.receiveExplicitActive) {
        this.receiveExplicitActive = false;
        tasks.push(this.client.stopReceive({ ifIdle: true }).catch(function () {}));
    }
    return Promise.all(tasks);
};

LocalSendUIController.prototype.syncToolbarSelection = function () {
    var self = this;
    var tab = this.activeTab;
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
        this.refreshLocalStorage();
        this.refreshUsbDrives();
        if (this.connected && !this.isDaemonIncompatible() && !this.sendDiscoveryLease) {
            this.startSendDiscovery();
        }
    } else if (prev === 'send' && this.sendDiscoveryLease) {
        var hasOutTransfer = !!(this.state && this.state.activeTransfer && this.state.activeTransfer.direction === 'out');
        if (!hasOutTransfer && this.connected) {
            this.sendDiscoveryLease = false;
            this.client.stopDiscovery().catch(function () {});
        }
    } else if (tab === 'receive' || tab === 'settings') {
        this.refreshLocalStorage();
    }

    this.render();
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
    if (!msg || this.popupOpen || !this.isAnyScreenVisible()) return Promise.resolve();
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

LocalSendUIController.prototype.onVehicleSleep = function () {
    this._cleanupDiagLogTemp();
    this.receiveExplicitActive = false;
    this.sendDiscoveryLease = false;
    if (this._bgTimer) {
        clearTimeout(this._bgTimer);
        this._bgTimer = null;
    }
    if (this.statusPopupTimer) {
        clearTimeout(this.statusPopupTimer);
        this.statusPopupTimer = null;
    }
    if (this.connected) {
        if (this.state && (this.state.receiving || this.state.draining) && this.state.receiveOwner === 'self') {
            this.client.stopReceive({ ifIdle: false }).catch(function () {});
        }
        if (this.state && this.state.discovering) {
            this.client.stopDiscovery().catch(function () {});
        }
    }
    this.render();
};

LocalSendUIController.prototype.render = function () {
    this.renderMain();
    if (this.popupOpen) this.renderIncomingPopup();
    if (this.ui.isVisible && this.ui.isVisible('RECEIVED_FILES')) this.renderReceivedFiles();
    if (this.ui.isVisible && this.ui.isVisible('FILE_DETAILS')) this.renderFileDetails();
    if (this.ui.isVisible && this.ui.isVisible('PICK_USB_FILES')) this.renderUsbPicker();
    if (this.ui.isVisible && this.ui.isVisible('TRUSTED_DEVICES')) this.renderTrustedDevices();
    if (this.ui.isVisible && this.ui.isVisible('DIAGNOSTICS')) this.renderDiagnostics();
    if (this.ui.isVisible && this.ui.isVisible('ABOUT')) this.renderAbout();
};

LocalSendUIController.prototype.renderMain = function () {
    var tab = this.activeTab;
    var titleSuffix = tab === 'send' ? 'Send' : (tab === 'settings' ? 'Settings' : 'Receive');
    this.ui.text('MAIN_TITLE', 'MGU LocalSend - ' + titleSuffix);

    this.renderReceivePane(tab === 'receive');
    this.renderSendPane(tab === 'send');
    this.renderSettingsPane(tab === 'settings');
};

Object.assign(
    LocalSendUIController.prototype,
    receiveView,
    sendView,
    filesView,
    settingsView,
    diagnosticsView
);

module.exports = {
    MIN_DAEMON_VERSION: MIN_DAEMON_VERSION,
    MIN_DAEMON_API: MIN_DAEMON_API,
    ERROR_MESSAGES: helpers.ERROR_MESSAGES,
    LocalSendUIController: LocalSendUIController,
    formatBytes: helpers.formatBytes,
    formatCountdown: helpers.formatCountdown,
    friendlyError: helpers.friendlyError
};
