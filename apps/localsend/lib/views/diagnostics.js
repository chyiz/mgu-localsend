'use strict';
/**
 * lib/views/diagnostics.js - Session Diagnostics screen, verbose log toggle, and log export.
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var fs = require('fs');
var path = require('path');
var helpers = require('../ui_helpers');
var formatBytes = helpers.formatBytes;
var formatCountdown = helpers.formatCountdown;
var friendlyError = helpers.friendlyError;

module.exports = {
    openDiagnostics: function () {
        var self = this;
        this.confirmKey = null;
        this.diagNotice = '';
        this.renderDiagnostics();
        return this.refreshDiagnostics().then(function () {
            return self.ui.open('DIAGNOSTICS');
        });
    },

    refreshDiagnostics: function () {
        var self = this;
        if (!this.connected) {
            this.diagSnapshot = null;
            this.renderDiagnostics();
            return Promise.resolve();
        }
        return this.client.debugStatus().then(function (r) {
            self.diagSnapshot = (r && r.debug) || null;
            self.renderDiagnostics();
        }).catch(function (err) {
            self.diagNotice = friendlyError(err);
            self.renderDiagnostics();
        });
    },

    _sweepStaleDiagLogs: function () {
        var uid = typeof process.getuid === 'function' ? process.getuid() : 0;
        var prefix = 'mgu_localsend_log_' + uid + '_';
        try {
            if (!this.tmpDir || !fs.existsSync(this.tmpDir)) return;
            var entries = fs.readdirSync(this.tmpDir);
            for (var i = 0; i < entries.length; i++) {
                if (entries[i].indexOf(prefix) === 0) {
                    try { fs.unlinkSync(path.join(this.tmpDir, entries[i])); } catch (e) {}
                }
            }
        } catch (e) {}
    },

    _cleanupDiagLogTemp: function () {
        var prevPath = this._diagLogTempPath;
        if (prevPath) {
            try { fs.unlinkSync(prevPath); } catch (e) {}
            this._diagLogTempPath = '';
        }
        if (this.sendSelection && this.sendSelection.isTempLog &&
            (!prevPath || !this.sendSelection.path || this.sendSelection.path === prevPath)) {
            this.sendSelection = null;
        }
    },

    _readLocalAppLogTail: function (maxBytes) {
        if (!this.dataDir) return '';
        var p = path.join(this.dataDir, 'localsend.log');
        var prev = p + '.1';
        var parts = [];
        try { if (fs.existsSync(prev)) parts.push(fs.readFileSync(prev, 'utf8')); } catch (e) {}
        try { if (fs.existsSync(p)) parts.push(fs.readFileSync(p, 'utf8')); } catch (e) {}
        var text = parts.join('');
        if (text.length > maxBytes) {
            var sliced = text.slice(text.length - maxBytes);
            var nl = sliced.indexOf('\n');
            return nl >= 0 ? sliced.slice(nl + 1) : sliced;
        }
        return text;
    },

    onToggleDebugLog: function () {
        var self = this;
        if (!this.connected || typeof this.client.setDebugLog !== 'function') {
            this.diagNotice = 'LocalSend Service is unavailable.';
            this.renderDiagnostics();
            return Promise.resolve();
        }
        var cur = !!((this.diagSnapshot && this.diagSnapshot.debugLog) || (this.state && this.state.debugLog));
        var next = !cur;
        return this.client.setDebugLog(next).then(function (r) {
            if (r && r.debug) self.diagSnapshot = r.debug;
            self.log.info('Diagnostic logging ' + (next ? 'enabled' : 'disabled'));
            self.diagNotice = next
                ? 'Detailed diagnostic logging enabled.'
                : 'Detailed diagnostic logging turned off.';
            self.renderDiagnostics();
        }).catch(function (err) {
            self.log.warn('setDebugLog failed: ' + (err && err.message || err));
            self.diagNotice = friendlyError(err);
            self.renderDiagnostics();
        });
    },

    onSendDiagnosticLog: function () {
        var self = this;
        if (!this.connected) {
            this.diagNotice = 'LocalSend Service is unavailable.';
            this.renderDiagnostics();
            return Promise.resolve();
        }
        if (this.isDaemonIncompatible()) {
            this.diagNotice = 'Update MGU LocalSend Service in MGU Store first.';
            this.renderDiagnostics();
            return Promise.resolve();
        }

        var daemonLogPromise = typeof this.client.getDebugLog === 'function'
            ? this.client.getDebugLog().then(function (r) { return (r && r.logText) ? String(r.logText) : ''; })
                .catch(function (err) {
                    self.log.warn('getDebugLog failed: ' + (err && err.message || err));
                    return '(daemon log unavailable: ' + (err && err.message || err) + ')';
                })
            : Promise.resolve('');

        return daemonLogPromise.then(function (daemonText) {
            var appText = self._readLocalAppLogTail(32 * 1024);
            var st = self.state || {};
            var stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
            var report = [
                '=== MGU LocalSend Diagnostic Log ===',
                'Timestamp: ' + new Date().toISOString(),
                'App Version: ' + (self.appVersion || 'unknown'),
                'Service Version: ' + (st.version || 'unknown'),
                'Verbose Logging: ' + (st.debugLog ? 'on' : 'off'),
                'Received Files: ' + self.inboxItems.length + ' (' + formatBytes(self.inboxTotalBytes) + ')',
                '',
                '--- App Log (localsend.log) ---',
                appText || '(empty)',
                '',
                '--- Service Log (daemon.log) ---',
                daemonText || '(empty)',
                ''
            ].join('\n');

            var uid = typeof process.getuid === 'function' ? process.getuid() : 0;
            var fileName = 'mgu_localsend_log_' + stamp + '.txt';
            var tmpPath = path.join(self.tmpDir, 'mgu_localsend_log_' + uid + '_' + Date.now() + '.txt');
            self._cleanupDiagLogTemp();
            fs.writeFileSync(tmpPath, report, { encoding: 'utf8', mode: 0o640 });
            self._diagLogTempPath = tmpPath;

            self.sendSelection = {
                path: tmpPath,
                name: fileName,
                size: Buffer.byteLength(report, 'utf8'),
                sourceLabel: 'Diagnostic Log',
                isTempLog: true
            };
            self.setSendNotice('Choose your phone below to send the diagnostic log.');
            self.ui.close('DIAGNOSTICS');
            self.switchTab('send');
        }).catch(function (err) {
            self.log.warn('onSendDiagnosticLog failed: ' + (err && err.message || err));
            self.diagNotice = friendlyError(err);
            self.renderDiagnostics();
        });
    },

    onForceResetSession: function () {
        var self = this;
        if (!this.connected) return Promise.resolve();
        if (!this.armConfirm('diag_reset')) return Promise.resolve();
        return this.client.debugForceReset().then(function (r) {
            self.diagSnapshot = (r && r.debug) || null;
            self.receiveExplicitActive = false;
            self.sendDiscoveryLease = false;
            self.ownOutboundSend = false;
            self.diagNotice = 'All active sessions have been reset.';
            self.render();
        }).catch(function (err) {
            self.diagNotice = friendlyError(err);
            self.renderDiagnostics();
        });
    },

    renderDiagnostics: function () {
        var ui = this.ui;
        var dbg = this.diagSnapshot;

        ui.text('DIAG_HDR', 'Active Session Status');
        if (!this.connected) {
            ui.text('DIAG_SUMMARY', 'LocalSend Service is offline.');
            ui.text('DIAG_CLIENTS', 'Connected apps: None');
        } else if (!dbg) {
            ui.text('DIAG_SUMMARY', 'Loading active session status...');
            ui.text('DIAG_CLIENTS', '');
        } else {
            var lines = [];
            if (dbg.sharingActive) {
                var endpoint = dbg.localIp ? (dbg.localIp + ':' + dbg.port) : ('port ' + dbg.port);
                lines.push('Wireless radio: Active (' + endpoint + ', ' + (dbg.peerCount || 0) + ' nearby)');
            } else {
                lines.push('Wireless radio: Idle (offline)');
            }

            if (dbg.receiveLease) {
                var rl = dbg.receiveLease;
                var ownerLabel = rl.appName ? (rl.appName + ' [' + rl.ownerApp + ']') : rl.ownerApp;
                var stateLabel = rl.state === 'draining'
                    ? 'finishing in background'
                    : (rl.state === 'transferring' ? 'receiving' : ('waiting, ' + formatCountdown(rl.remainingSec) + ' left'));
                lines.push('Receive session: ' + ownerLabel + ' (' + stateLabel + ')');
            } else {
                lines.push('Receive session: None');
            }

            if (dbg.activeTransfer) {
                var at = dbg.activeTransfer;
                var dirLabel = at.direction === 'in' ? 'Receiving' : 'Sending';
                lines.push('Active transfer: ' + dirLabel + ' by ' + (at.ownerApp || 'app') +
                    ' (' + (at.filesDone || 0) + '/' + (at.filesTotal || 1) + ', ' + (at.percent || 0) + '%)');
            } else {
                lines.push('Active transfer: None');
            }

            lines.push('Discovery sessions: ' + (dbg.discoveryLeaseCount || 0));
            ui.text('DIAG_SUMMARY', lines.join('\n'));

            var clients = dbg.connectedClients || [];
            if (!clients.length) {
                ui.text('DIAG_CLIENTS', 'Connected apps: None');
            } else {
                var tags = clients.map(function (c) {
                    var roles = [];
                    if (c.ownsReceive) roles.push('receive');
                    if (c.discoveryLeases > 0) roles.push('discovery');
                    return c.appId + (roles.length ? ' (' + roles.join(', ') + ')' : '');
                });
                ui.text('DIAG_CLIENTS', 'Connected apps: ' + tags.join(', '));
            }
        }

        ui.visible('DIAG_NOTICE', !!this.diagNotice);
        if (this.diagNotice) ui.text('DIAG_NOTICE', this.diagNotice);

        ui.cells('BTN_DIAG_REFRESH', 0, {
            Text1stRow: 'Refresh Status',
            Text2ndRow: 'Update current session and transfer owners'
        });
        var debugOn = !!((dbg && dbg.debugLog) || (this.state && this.state.debugLog));
        ui.cells('BTN_DIAG_LOG', 0, {
            Text1stRow: 'Diagnostic Logging',
            Text2ndRow: debugOn
                ? 'On - Detailed activity saved for troubleshooting'
                : 'Off - Basic errors only'
        });
        ui.cells('BTN_DIAG_SEND_LOG', 0, {
            Text1stRow: 'Send Diagnostic Log',
            Text2ndRow: 'Send troubleshooting log to your phone'
        });
        var armed = this.isConfirmArmed('diag_reset');
        ui.cells('BTN_DIAG_RESET', 0, {
            Text1stRow: armed ? 'Confirm Reset Active Session' : 'Reset Active Session',
            Text2ndRow: armed
                ? 'Press again to close active sessions across all apps'
                : 'Use if another app left a transfer session stuck'
        });
    }
};
