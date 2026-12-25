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
var fs = require('fs');
var path = require('path');
var LocalFileStore = require('./local_files').LocalFileStore;
var meetsMinVersion = require('./mgu_localsend_client').meetsMinVersion;
var helpers = require('./lib/ui_helpers');
var i18n = require('./i18n');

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

var TOOLBAR_ITEMS = ['TB_RECEIVE', 'TB_SEND', 'TB_SETTINGS'];

var STATIC_BUTTON_EN_LABELS = {
    BTN_CANCEL_RCV: 'Cancel Transfer',
    BTN_SND_CANCEL: 'Cancel Transfer',
    BTN_SND_REFRESH: 'Refresh Nearby Devices',
    INBOX_PREV: 'Previous Page',
    INBOX_NEXT: 'Next Page',
    PUSB_UP: 'Up One Folder',
    PUSB_PREV: 'Previous Page',
    PUSB_NEXT: 'Next Page',
    FILE_DETAILS_TITLE: 'File Details',
    PICK_USB_FILES_TITLE: 'Select USB File',
    TRUSTED_DEVICES_TITLE: 'Trusted Devices',
    DIAGNOSTICS_TITLE: 'Session Diagnostics',
    ABOUT_TITLE: 'About'
};

function LocalSendUIController(opts) {
    opts = opts || {};
    this.ui = opts.ui;
    this.client = opts.client;
    this.settings = opts.settings || null;
    this.dataDir = opts.dataDir || '';
    this.tmpDir = opts.tmpDir || '/tmp';
    this.autoOffSecFallback = 300;
    this.languageFallback = 'auto';
    this._langBySource = {
        hmicontext: null,
        hmicontext2: null,
        cli: i18n.parseCliLanguage(opts.argv)
    };
    this._lastBundleLang = null;
    this._cachedSidBase = opts.baseSidStrings || null;
    this._sidBaseChecked = !!opts.baseSidStrings;
    this._textCache = Object.create(null);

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

    // Send selection: { path, name, size, sourceLabel, sourceType?, sourceDrive?, isTempLog? }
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

LocalSendUIController.prototype.getLanguageSetting = function () {
    var raw = this.settings && typeof this.settings.get === 'function'
        ? this.settings.get('language')
        : this.languageFallback;
    if (raw === undefined || raw === null || raw === '') raw = this.languageFallback;
    return i18n.normalizeLanguageSetting(raw);
};

LocalSendUIController.prototype.setLanguageSetting = function (val) {
    var norm = i18n.normalizeLanguageSetting(val);
    this.languageFallback = norm;
    if (this.settings && typeof this.settings.set === 'function') {
        this.settings.set('language', norm);
    }
};

LocalSendUIController.prototype.getDetectedLanguage = function () {
    return i18n.selectDetectedLanguage(this._langBySource);
};

LocalSendUIController.prototype.activeLang = function () {
    return i18n.resolveLanguage(
        this.getLanguageSetting(),
        this.getDetectedLanguage(),
        this._langBySource.cli
    );
};

LocalSendUIController.prototype.t = function (key, fallbackText) {
    var args = Array.prototype.slice.call(arguments, 2);
    var callArgs = [this.activeLang(), key, fallbackText].concat(args);
    return i18n.tr.apply(null, callArgs);
};

LocalSendUIController.prototype.errText = function (err) {
    return helpers.friendlyError(err, this.activeLang());
};

LocalSendUIController.prototype.onHmiDisplayLanguage = function (rawVal, sourceName) {
    var parsed = i18n.parseHmiLanguage(rawVal);
    if (!parsed) return Promise.resolve();
    var slot = sourceName === 'HMIContext2' ? 'hmicontext2' : 'hmicontext';
    this._langBySource[slot] = Object.assign({ source: sourceName || 'HMIContext' }, parsed);
    var nextLang = this.activeLang();
    if (nextLang !== this._lastBundleLang) {
        this.log.info('iDrive language changed (' + (sourceName || 'HMIContext') + ': ' + parsed.enumName + ') -> ' + nextLang);
        return this.applyRhmiLanguage(nextLang);
    }
    return Promise.resolve();
};

LocalSendUIController.prototype.loadBaseSidStrings = function () {
    if (this._sidBaseChecked) return this._cachedSidBase;
    this._sidBaseChecked = true;
    var candidates = [
        path.join(__dirname, '..', 'rhmiData', 'variantGroups', 'Common', 'texts', 'en_GB.json'),
        path.join(__dirname, '..', '..', 'rhmiData', 'strings', 'en_GB.json')
    ];
    if (this.dataDir) {
        candidates.push(path.join(this.dataDir, '..', 'rhmiData', 'strings', 'en_GB.json'));
    }
    for (var i = 0; i < candidates.length; i++) {
        try {
            if (fs.existsSync(candidates[i])) {
                this._cachedSidBase = JSON.parse(fs.readFileSync(candidates[i], 'utf8'));
                return this._cachedSidBase;
            }
        } catch (e) { /* try next */ }
    }
    return null;
};

LocalSendUIController.prototype._findStringBundle = function () {
    var ui = this.ui;
    if (!ui) return null;
    if (ui.rhmi && typeof ui.rhmi.getStringBundle === 'function') {
        try {
            var rb = ui.rhmi.getStringBundle();
            if (rb && typeof rb.setStrings === 'function') return rb;
        } catch (e) {}
    }
    if (typeof ui.comp !== 'function') return null;
    var probeIds = ['MAIN', 'MAIN_TOOLBAR', 'TB_RECEIVE', 'RCV_HDR', 'SET_HDR', 'RECEIVED_FILES', 'INCOMING_POPUP', 'STATUS_POPUP'];
    for (var i = 0; i < probeIds.length; i++) {
        var c = ui.comp(probeIds[i]);
        if (c && typeof c.getStringBundle === 'function') {
            try {
                var b = c.getStringBundle();
                if (b && typeof b.setStrings === 'function') return b;
            } catch (e) {}
        }
    }
    return null;
};

LocalSendUIController.prototype._refreshStaticControls = function (targetLang, bundlePatched) {
    var ui = this.ui;
    var tasks = [];

    if (bundlePatched && ui && typeof ui.comp === 'function') {
        for (var t = 0; t < TOOLBAR_ITEMS.length; t++) {
            var tbComp = ui.comp(TOOLBAR_ITEMS[t]);
            if (tbComp && typeof tbComp.setValue === 'function') {
                var tbDesc = tbComp._uiDescription && tbComp._uiDescription.cells && tbComp._uiDescription.cells.ToolbarText;
                if (tbDesc && tbDesc.type === 'StringId' && tbDesc.value) {
                    tasks.push(Promise.resolve().then((function (c, sid) {
                        return function () { return c.setValue('ToolbarText', sid, 'StringId'); };
                    })(tbComp, tbDesc.value)).catch(function () {}));
                }
            }
        }
    }

    var btnKeys = Object.keys(STATIC_BUTTON_EN_LABELS);
    for (var i = 0; i < btnKeys.length; i++) {
        var bk = btnKeys[i];
        if (!ui || (typeof ui.comp === 'function' && !ui.comp(bk))) continue;
        tasks.push(this._setText(bk, i18n.trRhmi(targetLang, STATIC_BUTTON_EN_LABELS[bk]), { force: true }));
    }

    return Promise.all(tasks);
};

LocalSendUIController.prototype.applyRhmiLanguage = function (lang, force) {
    var self = this;
    var targetLang = i18n.normalizeActiveLang(lang);
    if (!force && this._lastBundleLang === targetLang) {
        return Promise.resolve(false);
    }
    this._lastBundleLang = targetLang;
    this._textCache = Object.create(null);

    var bundle = this._findStringBundle();
    var baseSids = bundle ? this.loadBaseSidStrings() : null;

    if (bundle && baseSids) {
        var patch = {};
        var keys = Object.keys(baseSids);
        for (var i = 0; i < keys.length; i++) {
            var k = keys[i];
            if (k.indexOf('SID_CN_DYNAMIC_') === 0) continue;
            var val = baseSids[k];
            if (!val) continue;
            patch[k] = targetLang !== 'en' ? i18n.trRhmi(targetLang, val) : val;
        }
        return Promise.resolve().then(function () {
            return bundle.setStrings(patch);
        }).then(function () {
            return true;
        }, function () {
            return false;
        }).then(function (ok) {
            return self._refreshStaticControls(targetLang, ok).then(function () {
                self.render();
                return ok;
            });
        });
    }

    this._refreshStaticControls(targetLang, false);
    this.render();
    return Promise.resolve(false);
};

LocalSendUIController.prototype._setText = function (name, text, opts) {
    var str = String(text == null ? '' : text);
    var force = !!(opts && opts.force);
    var cacheKey = name + '\x00Text';
    if (!force && this._textCache[cacheKey] === str) {
        return Promise.resolve();
    }
    this._textCache[cacheKey] = str;
    var ui = this.ui;
    if (ui && ui._hmiText && typeof ui.comp === 'function') {
        var comp = ui.comp(name);
        if (!comp) return Promise.resolve();
        var p = ui._hmiText.set(comp, name, 0, 'Text', str, { reuseStaticSid: true });
        return typeof ui._try === 'function' ? ui._try('text ' + name, p) : Promise.resolve(p);
    }
    return ui.text(name, str);
};

LocalSendUIController.prototype._setCells = function (name, obj, opts) {
    var force = !!(opts && opts.force);
    var keys = Object.keys(obj);
    var changed = null;
    for (var i = 0; i < keys.length; i++) {
        var k = keys[i];
        var str = String(obj[k] == null ? '' : obj[k]);
        var cacheKey = name + '\x00' + k;
        if (force || this._textCache[cacheKey] !== str) {
            this._textCache[cacheKey] = str;
            if (!changed) changed = {};
            changed[k] = str;
        }
    }
    if (!changed) return Promise.resolve();
    var ui = this.ui;
    if (ui && ui._hmiText && typeof ui.comp === 'function') {
        var comp = ui.comp(name);
        if (!comp) return Promise.resolve();
        var cKeys = Object.keys(changed);
        return Promise.all(cKeys.map(function (ck) {
            var p = ui._hmiText.set(comp, name, 0, ck, changed[ck], { reuseStaticSid: true });
            return typeof ui._try === 'function' ? ui._try('cell ' + name + '.' + ck, p) : Promise.resolve(p);
        }));
    }
    return ui.cells(name, 0, changed);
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
    this.log.info('localsend started' + (this.appVersion ? (' v' + this.appVersion) : '') +
        ' dataDir=' + (this.dataDir || '(none)') +
        ' lang=' + this.activeLang() + ' (' + this.getLanguageSetting() + ')');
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
    ui.onClick('SET_LANGUAGE', function () { return self.onCycleLanguage(); });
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
            self.setReceiveNotice(self.t('rcv.notice.preempted', 'Receiving switched to another app.'));
        } else {
            self.setReceiveNotice(self.t('rcv.notice.ended', 'Receiving session ended.'));
        }
        self.render();
    });

    this.syncToolbarSelection();
    this.applyRhmiLanguage(this.activeLang(), true);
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
        this._setText('ST_POP_TITLE', title || this.t('popup.transferComplete', 'Transfer Complete'), { force: true }),
        this._setText('ST_POP_BODY', msg, { force: true }),
        this._setText('BTN_ST_POP_OK', this.t('popup.ok', 'OK'), { force: true })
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
    var titleSuffix = tab === 'send'
        ? this.t('tab.send', 'Send')
        : (tab === 'settings' ? this.t('tab.settings', 'Settings') : this.t('tab.receive', 'Receive'));
    this._setText('MAIN_TITLE', this.t('main.title', 'MGU LocalSend - {0}', titleSuffix));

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
