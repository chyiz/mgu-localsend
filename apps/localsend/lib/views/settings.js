'use strict';
/**
 * lib/views/settings.js - Settings tab, Trusted Devices, and About views.
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var helpers = require('../ui_helpers');
var TRUSTED_SLOTS = helpers.TRUSTED_SLOTS;
var TIMER_CHOICES = helpers.TIMER_CHOICES;
var formatBytes = helpers.formatBytes;
var formatTimerLabel = helpers.formatTimerLabel;

module.exports = {
    onNewRandomName: function () {
        var self = this;
        if (!this.connected) return Promise.resolve();
        return this.client.newRandomName().then(function () {
            self.render();
        }).catch(function () {});
    },

    onCycleTimer: function () {
        var cur = this.getAutoOffSec();
        var idx = TIMER_CHOICES.indexOf(cur);
        var next = TIMER_CHOICES[(idx + 1) % TIMER_CHOICES.length];
        this.setAutoOffSec(next);
        this.render();
        return Promise.resolve();
    },

    onToggleAutoAccept: function () {
        var self = this;
        if (!this.connected) return Promise.resolve();
        var next = !(this.state && this.state.autoAcceptTrusted);
        return this.client.setAutoAccept(next).then(function () {
            self.render();
        }).catch(function () {});
    },

    openTrustedDevices: function () {
        this.confirmKey = null;
        this.renderTrustedDevices();
        return this.ui.open('TRUSTED_DEVICES');
    },

    onForgetTrustedSlot: function (idx) {
        var self = this;
        var list = (this.state && this.state.trusted) || [];
        var dev = list[idx];
        if (!dev || !this.connected) return Promise.resolve();
        if (!this.armConfirm('forget_' + dev.fingerprint)) return Promise.resolve();
        return this.client.forgetTrusted(dev.fingerprint).then(function () {
            self.renderTrustedDevices();
            self.renderMain();
        }).catch(function () {});
    },

    onClearAllStorage: function () {
        this.refreshLocalStorage();
        if (!this.inboxItems.length) return Promise.resolve();
        if (!this.armConfirm('clear_all')) return Promise.resolve();
        this.files.clearReceived();
        this.refreshLocalStorage();
        if (this.sendSelection && this.sendSelection.sourceLabel === 'Received Files') {
            this.sendSelection = null;
        }
        this.showStatusPopup('Storage Cleared', 'All received files have been removed.');
        this.render();
        return Promise.resolve();
    },

    openAbout: function () {
        var self = this;
        return Promise.resolve(this.renderAbout()).then(function () {
            return self.ui.open('ABOUT');
        });
    },

    renderSettingsPane: function (showSet) {
        var ui = this.ui;
        var st = this.state;

        ui.visible('SET_HDR', showSet);
        ui.visible('SET_NAME', showSet);
        ui.visible('SET_TIMER', showSet);
        ui.visible('SET_AUTO_ACCEPT', showSet);
        ui.visible('SET_TRUSTED', showSet);
        ui.visible('SET_STORAGE', showSet);
        ui.visible('SET_DIAG', showSet);
        ui.visible('SET_ABOUT', showSet);

        if (!showSet) return;

        var inCount = this.inboxItems.length;
        var inBytes = this.inboxTotalBytes;
        ui.text('SET_HDR', 'Settings');
        var curAlias = (st && st.alias) || 'Unavailable';
        var curTimer = formatTimerLabel(this.getAutoOffSec());
        var autoAcc = !!(st && st.autoAcceptTrusted);
        var trustedCount = (st && st.trusted && st.trusted.length) || 0;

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
            Text1stRow: this.isConfirmArmed('clear_all') ? 'Confirm Clear Received Files' : 'Received Files Storage',
            Text2ndRow: this.isConfirmArmed('clear_all')
                ? 'Press again to remove all received files'
                : (inCount > 0
                    ? inCount + (inCount === 1 ? ' file' : ' files') + ' (' + formatBytes(inBytes) + ')  -  Press twice to clear'
                    : 'No received files saved')
        });
        ui.cells('SET_DIAG', 0, {
            Text1stRow: 'Session Diagnostics',
            Text2ndRow: 'Inspect active app sessions or reset a stuck session'
        });
        ui.cells('SET_ABOUT', 0, {
            Text1stRow: 'About',
            Text2ndRow: this.appVersion
                ? ('MGU LocalSend v' + this.appVersion + '  -  Protocol and open-source credits')
                : 'Protocol and open-source credits'
        });
    },

    renderTrustedDevices: function () {
        var ui = this.ui;
        var list = (this.state && this.state.trusted) || [];
        ui.text('TR_HDR', list.length > 0
            ? 'Devices you trusted in MGU LocalSend. Press twice to remove.'
            : 'No trusted devices yet. Choose Accept & Trust on an incoming transfer to add a device.');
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
    },

    renderAbout: function () {
        var ui = this.ui;
        var protoVer = (this.state && this.state.protocolVersion) || '2.2';
        var lines = [
            this.appVersion ? ('MGU LocalSend - Version ' + this.appVersion) : 'MGU LocalSend',
            'LocalSend Protocol: v' + protoVer + ' compatible',
            '',
            'Unofficial open-source LocalSend client for BMW iDrive. Not affiliated with or endorsed by LocalSend or BMW AG.',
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
            'github.com/chyiz/mgu-localsend (MIT License)'
        ];
        return ui.text('ABT_BODY', lines.join('\n'));
    }
};
