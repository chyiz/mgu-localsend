'use strict';
/**
 * lib/views/settings.js - Settings tab, Trusted Devices, and About views.
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var helpers = require('../ui_helpers');
var i18n = require('../../i18n');
var TRUSTED_SLOTS = helpers.TRUSTED_SLOTS;
var TIMER_CHOICES = helpers.TIMER_CHOICES;
var LANG_CHOICES = i18n.LANG_CHOICES;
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

    onCycleLanguage: function () {
        var cur = this.getLanguageSetting();
        var idx = LANG_CHOICES.indexOf(cur);
        var next = LANG_CHOICES[(idx + 1) % LANG_CHOICES.length];
        this.setLanguageSetting(next);
        var targetLang = this.activeLang();
        this.log.info('Language setting changed: ' + next + ' (active=' + targetLang + ')');
        if (targetLang !== this._lastBundleLang) {
            return this.applyRhmiLanguage(targetLang);
        }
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
        if (this.sendSelection && (this.sendSelection.sourceType === 'received' || this.sendSelection.sourceLabel === 'Received Files')) {
            this.sendSelection = null;
        }
        this.showStatusPopup(
            this.t('set.storage.clearedTitle', 'Storage Cleared'),
            this.t('set.storage.clearedBody', 'All received files have been removed.')
        );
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
        ui.visible('SET_LANGUAGE', showSet);
        ui.visible('SET_DIAG', showSet);
        ui.visible('SET_ABOUT', showSet);

        if (!showSet) return;

        var lang = this.activeLang();
        var langSetting = this.getLanguageSetting();
        var inCount = this.inboxItems.length;
        var inBytes = this.inboxTotalBytes;
        this._setText('SET_HDR', this.t('set.hdr', 'Settings'));
        var curAlias = (st && st.alias) || this.t('set.unavailable', 'Unavailable');
        var curTimer = formatTimerLabel(this.getAutoOffSec(), lang);
        var autoAcc = !!(st && st.autoAcceptTrusted);
        var trustedCount = (st && st.trusted && st.trusted.length) || 0;
        var activeLangName = this.t('langName.' + lang, i18n.LANG_FALLBACK_NAMES[lang] || lang);

        this._setCells('SET_NAME', {
            Text1stRow: this.t('set.name.title', 'Car Name'),
            Text2ndRow: this.t('set.name.sub', '{0}  -  Tap for a new random name', curAlias)
        });
        this._setCells('SET_TIMER', {
            Text1stRow: this.t('set.timer.title', 'Auto-Off Timer'),
            Text2ndRow: this.t('set.timer.sub', '{0}  -  Tap to change (3 / 5 / 10 min)', curTimer)
        });
        this._setCells('SET_AUTO_ACCEPT', {
            Text1stRow: this.t('set.autoAccept.title', 'Auto-Accept Trusted Devices'),
            Text2ndRow: autoAcc
                ? this.t('set.autoAccept.on', 'On  -  Trusted devices while receiving')
                : this.t('set.autoAccept.off', 'Off  -  Always ask before saving')
        });
        this._setCells('SET_TRUSTED', {
            Text1stRow: this.t('set.trusted.title', 'Trusted Devices'),
            Text2ndRow: trustedCount > 0
                ? (trustedCount === 1
                    ? this.t('set.trusted.one', '1 device')
                    : this.t('set.trusted.many', '{0} devices', trustedCount))
                : this.t('set.trusted.none', 'None')
        });
        this._setCells('SET_STORAGE', {
            Text1stRow: this.isConfirmArmed('clear_all')
                ? this.t('set.storage.confirmTitle', 'Confirm Clear Received Files')
                : this.t('set.storage.title', 'Received Files Storage'),
            Text2ndRow: this.isConfirmArmed('clear_all')
                ? this.t('set.storage.confirmSub', 'Press again to remove all received files')
                : (inCount > 0
                    ? (inCount === 1
                        ? this.t('set.storage.oneSub', '1 file ({0})  -  Press twice to clear', formatBytes(inBytes))
                        : this.t('set.storage.manySub', '{0} files ({1})  -  Press twice to clear', inCount, formatBytes(inBytes)))
                    : this.t('set.storage.emptySub', 'No received files saved'))
        });
        this._setCells('SET_LANGUAGE', {
            Text1stRow: this.t('set.language.title', 'Language'),
            Text2ndRow: langSetting === 'auto'
                ? this.t('set.language.autoSub', 'Auto (iDrive)  -  {0}  -  Tap to change', activeLangName)
                : this.t('set.language.manualSub', '{0}  -  Tap to change', activeLangName)
        });
        this._setCells('SET_DIAG', {
            Text1stRow: this.t('set.diag.title', 'Session Diagnostics'),
            Text2ndRow: this.t('set.diag.sub', 'Inspect active app sessions or reset a stuck session')
        });
        this._setCells('SET_ABOUT', {
            Text1stRow: this.t('set.about.title', 'About'),
            Text2ndRow: this.appVersion
                ? this.t('set.about.subVer', 'MGU LocalSend v{0}  -  Protocol and open-source credits', this.appVersion)
                : this.t('set.about.subNoVer', 'Protocol and open-source credits')
        });
    },

    renderTrustedDevices: function () {
        var ui = this.ui;
        var list = (this.state && this.state.trusted) || [];
        this._setText('TRUSTED_DEVICES_TITLE', this.t('trusted.title', 'Trusted Devices'));
        this._setText('TR_HDR', list.length > 0
            ? this.t('trusted.hdr.list', 'Devices you trusted in MGU LocalSend. Press twice to remove.')
            : this.t('trusted.hdr.empty', 'No trusted devices yet. Choose Accept & Trust on an incoming transfer to add a device.'));
        for (var i = 0; i < TRUSTED_SLOTS; i++) {
            var dev = list[i];
            ui.visible('TR_SLOT_' + i, !!dev);
            if (dev) {
                var armed = this.isConfirmArmed('forget_' + dev.fingerprint);
                this._setCells('TR_SLOT_' + i, {
                    Text1stRow: armed
                        ? this.t('trusted.confirmRemove', 'Confirm Remove {0}', dev.alias || this.t('common.deviceCap', 'Device'))
                        : (dev.alias || this.t('trusted.defaultName', 'Trusted Device')),
                    Text2ndRow: armed
                        ? this.t('trusted.confirmSub', 'Press again to remove from trusted list')
                        : (dev.deviceModel || this.t('trusted.removeSub', 'Press twice to remove'))
                });
            }
        }
    },

    renderAbout: function () {
        var protoVer = (this.state && this.state.protocolVersion) || '2.2';
        this._setText('ABOUT_TITLE', this.t('about.title', 'About'));
        var lines = [
            this.appVersion
                ? this.t('about.verLine', 'MGU LocalSend - Version {0}', this.appVersion)
                : 'MGU LocalSend',
            this.t('about.protoLine', 'LocalSend Protocol: v{0} compatible', protoVer),
            '',
            this.t('about.disclaimer', 'Unofficial open-source LocalSend client for BMW iDrive. Not affiliated with or endorsed by LocalSend or BMW AG.'),
            '',
            this.t('about.creditsHdr', 'Open-Source Credits:'),
            '- localgo (bethropolis/localgo) - MIT License',
            this.t('about.localgoDesc', '  LocalSend protocol, discovery, and transfer library.'),
            '',
            '- idrive7-apps kit (cauliflowermossgrape/idrive7-apps) - MIT License',
            this.t('about.kitDesc', '  BMW iDrive 7 app runtime and build tools.'),
            '',
            '- LocalSend Protocol Specification (localsend/protocol) - Apache-2.0 License',
            '',
            this.t('about.sourceHdr', 'Source Code:'),
            'github.com/chyiz/mgu-localsend (MIT License)'
        ];
        return this._setText('ABT_BODY', lines.join('\n'));
    }
};
