'use strict';
/**
 * lib/views/receive.js - Receive tab, incoming transfer prompt, and completion handlers.
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var helpers = require('../ui_helpers');
var formatBytes = helpers.formatBytes;
var formatCountdown = helpers.formatCountdown;
var formatTimerLabel = helpers.formatTimerLabel;
var friendlyError = helpers.friendlyError;

module.exports = {
    handleIncomingStateChange: function (st) {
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
    },

    handleTransferDone: function (ev) {
        if (!ev || !ev.transfer) return;
        var tr = ev.transfer;
        var errCode = tr.errorCode || ev.errorCode || ev.code || '';
        if (tr.direction === 'in') {
            if (tr.state === 'done') {
                if (Array.isArray(ev.files) && ev.files.length) {
                    this.files.recordDelivered(ev.files);
                }
                this.refreshLocalStorage();
                var count = (ev.files && ev.files.length) || tr.filesDone || 1;
                var firstFile = (ev.files && ev.files[0] && ev.files[0].fileName) || tr.currentFile || 'file';
                var msg = count === 1
                    ? 'Saved ' + firstFile + ' to Received Files'
                    : 'Saved ' + count + ' files to Received Files';
                this.log.info('Receive complete: count=' + count + ' bytes=' + (tr.bytesTotal || 0) + ' from=' + (tr.peerAlias || 'device'));
                this.setReceiveNotice(msg);
                this.showStatusPopup(count > 1 ? 'Files Received' : 'File Received', msg);
            } else if (tr.state === 'partial') {
                if (Array.isArray(ev.files) && ev.files.length) {
                    this.files.recordDelivered(ev.files);
                }
                this.refreshLocalStorage();
                var pDone = (ev.files && ev.files.length) || Number(tr.filesDone) || 0;
                var pTotal = Number(tr.filesTotal) || pDone;
                var pMsg = pDone > 0
                    ? 'Saved ' + pDone + ' of ' + pTotal + ' files. Some files could not be received.'
                    : friendlyError('partial');
                this.log.warn('Receive partial: done=' + pDone + '/' + pTotal + ' err=' + (tr.error || errCode));
                this.setReceiveNotice(pMsg);
                this.showStatusPopup('Transfer Partially Complete', pMsg);
            } else if (tr.state === 'cancelled') {
                this.log.info('Receive cancelled');
                this.setReceiveNotice('Transfer cancelled.');
            } else if (tr.error || errCode) {
                this.log.warn('Receive failed: code=' + errCode + ' detail=' + (tr.error || ''));
                this.setReceiveNotice(friendlyError(errCode || 'delivery_failed'));
            }
        } else if (tr.direction === 'out') {
            if (!this.ownOutboundSend) return;
            this.ownOutboundSend = false;
            var sentWasTempLog = !!(this.sendSelection && this.sendSelection.isTempLog);
            if (sentWasTempLog) {
                this._cleanupDiagLogTemp();
                this.sendSelection = null;
            }
            if (this.activeTab !== 'send' && this.sendDiscoveryLease && this.connected) {
                this.sendDiscoveryLease = false;
                this.client.stopDiscovery().catch(function () {});
            }
            if (tr.state === 'done') {
                var outCount = Number(tr.filesDone) || Number(tr.filesTotal) || 1;
                var okMsg = outCount > 1
                    ? 'Sent ' + outCount + ' files to ' + (tr.peerAlias || 'device')
                    : 'Sent ' + (tr.currentFile || 'file') + ' to ' + (tr.peerAlias || 'device');
                this.log.info('Send complete: files=' + outCount + ' bytes=' + (tr.bytesTotal || 0) + ' to=' + (tr.peerAlias || 'device'));
                this.setSendNotice(okMsg);
                this.showStatusPopup(outCount > 1 ? 'Files Sent' : 'File Sent', okMsg);
            } else if (tr.state === 'cancelled') {
                this.log.info('Send cancelled');
                this.setSendNotice('Transfer cancelled.');
            } else if (tr.error || errCode) {
                this.log.warn('Send failed: code=' + errCode + ' detail=' + (tr.error || ''));
                this.setSendNotice(friendlyError(errCode || 'peer_unreachable'));
            }
        }
        this.render();
    },

    onToggleReceive: function () {
        var self = this;
        if (!this.connected) {
            this.setReceiveNotice('LocalSend Service is unavailable. Check MGU Store.');
            this.renderMain();
            return Promise.resolve();
        }
        if (this.isDaemonIncompatible()) {
            this.setReceiveNotice('Update MGU LocalSend Service in MGU Store to receive files.');
            this.renderMain();
            return Promise.resolve();
        }
        var st = this.state;
        var ownsRcv = !!(st && (st.receiving || st.draining) && st.receiveOwner === 'self');
        if (ownsRcv || this.receiveExplicitActive) {
            this.receiveExplicitActive = false;
            this.receiveExpiresAtMs = 0;
            return this.client.stopReceive({ ifIdle: false }).then(function () {
                self.setReceiveNotice('');
                self.render();
            }).catch(function (err) {
                self.setReceiveNotice(friendlyError(err));
                self.render();
            });
        }
        if (st && st.busy) {
            this.setReceiveNotice('Another transfer is in progress. Wait for it to finish and try again.');
            this.renderMain();
            return Promise.resolve();
        }
        var dur = this.getAutoOffSec();
        this.receiveExplicitActive = true;
        return this.client.startReceive({
            durationSec: dur,
            destSubdir: 'received',
            appName: 'LocalSend'
        }).then(function () {
            self.setReceiveNotice('');
            self.render();
        }).catch(function (err) {
            self.receiveExplicitActive = false;
            self.receiveExpiresAtMs = 0;
            self.log.warn('startReceive failed: ' + (err && err.message || err));
            self.setReceiveNotice(friendlyError(err));
            self.render();
        });
    },

    onRespondIncoming: function (accept, trust) {
        var self = this;
        var pend = this.state && this.state.pendingIncoming;
        this.popupOpen = false;
        this.ui.close('INCOMING_POPUP');
        if (!pend) return Promise.resolve();
        var opts = accept ? { trust: !!trust } : undefined;
        return this.client.respondIncoming(pend.transferId, accept, opts).then(function () {
            if (!accept) self.setReceiveNotice('Incoming transfer declined');
            self.render();
        }).catch(function (err) {
            self.setReceiveNotice(friendlyError(err));
            self.render();
        });
    },

    onCancelTransfer: function () {
        var self = this;
        if (!this.connected) return Promise.resolve();
        return this.client.cancelTransfer().then(function () {
            self.render();
        }).catch(function (err) {
            if (self.activeTab === 'send') self.setSendNotice(friendlyError(err));
            else self.setReceiveNotice(friendlyError(err));
            self.render();
        });
    },

    renderReceivePane: function (showRcv) {
        var ui = this.ui;
        var st = this.state;

        ui.visible('RCV_HDR', showRcv);
        ui.visible('RCV_STATUS', showRcv);
        ui.visible('RCV_HINT', showRcv);
        ui.visible('BTN_TOGGLE_RCV', showRcv);
        ui.visible('BTN_RECEIVED_FILES', showRcv);

        var rcvNotice = Date.now() < this.receiveNoticeUntil ? this.receiveNotice : '';
        var tr = st && st.activeTransfer;
        var incomingTr = tr && tr.direction === 'in' ? tr : null;
        var pend = st && st.pendingIncoming;
        var inCount = this.inboxItems.length;
        var inBytes = this.inboxTotalBytes;

        if (!showRcv) {
            ui.visible('BTN_OPEN_INCOMING', false);
            ui.visible('BTN_CANCEL_RCV', false);
            return;
        }

        ui.text('RCV_HDR', 'Receive');
        if (!this.connected || !st) {
            ui.text('RCV_STATUS', 'Service unavailable');
            ui.text('RCV_HINT', 'Install or restart LocalSend Service in MGU Store to share files.');
            ui.cells('BTN_TOGGLE_RCV', 0, { Text1stRow: 'Start Receiving', Text2ndRow: 'Service unavailable' });
            ui.visible('BTN_OPEN_INCOMING', false);
            ui.visible('BTN_CANCEL_RCV', false);
        } else if (this.isDaemonIncompatible()) {
            ui.text('RCV_STATUS', 'Service update required');
            ui.text('RCV_HINT', 'Update MGU LocalSend Service in MGU Store to receive files.');
            ui.cells('BTN_TOGGLE_RCV', 0, { Text1stRow: 'Start Receiving', Text2ndRow: 'Update required in MGU Store' });
            ui.visible('BTN_OPEN_INCOMING', false);
            ui.visible('BTN_CANCEL_RCV', false);
        } else {
            var alias = st.alias || 'My BMW';
            var timerStr = formatTimerLabel(this.getAutoOffSec());
            var isReceiving = !!(st.receiving && st.receiveOwner === 'self');
            var isDraining = !!(st.draining && st.receiveOwner === 'self');

            if (isReceiving) {
                var remSec = this.getRemainingReceiveSec();
                var cd = remSec > 0 ? ' (' + formatCountdown(remSec) + ' left)' : '';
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
            } else if (isDraining) {
                ui.text('RCV_STATUS', 'Finishing transfer  -  Car name: ' + alias);
                if (incomingTr) {
                    ui.text('RCV_HINT', 'Receiving ' + (incomingTr.currentFile || 'file') + ' from ' +
                        (incomingTr.peerAlias || 'device') + ' (' + (incomingTr.percent || 0) + '%)');
                } else {
                    ui.text('RCV_HINT', 'Completing active file transfer...');
                }
                ui.cells('BTN_TOGGLE_RCV', 0, { Text1stRow: 'Stop Receiving', Text2ndRow: 'Cancel transfer and go offline' });
            } else {
                ui.text('RCV_STATUS', (st.busy ? 'Busy' : 'Offline') + '  -  Car name: ' + alias);
                if (rcvNotice) {
                    ui.text('RCV_HINT', rcvNotice);
                } else if (st.busy) {
                    ui.text('RCV_HINT', 'Another app is currently transferring files. Wait for it to finish before receiving.');
                } else if (st.receiveOwner === 'other') {
                    ui.text('RCV_HINT', 'Another app is waiting to receive files. Start receiving here to switch to MGU LocalSend.');
                } else {
                    ui.text('RCV_HINT', 'Turn on receiving when ready to accept files. Turns off automatically after ' + timerStr + '.');
                }
                ui.cells('BTN_TOGGLE_RCV', 0, {
                    Text1stRow: 'Start Receiving',
                    Text2ndRow: st.busy
                        ? 'Unavailable during another transfer'
                        : (st.receiveOwner === 'other'
                            ? 'Switch receiving here for ' + timerStr
                            : 'Discoverable for ' + timerStr)
                });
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
        }

        ui.cells('BTN_RECEIVED_FILES', 0, {
            Text1stRow: 'Received Files',
            Text2ndRow: inCount > 0
                ? inCount + (inCount === 1 ? ' file' : ' files') + ' - ' + formatBytes(inBytes)
                : 'No received files yet'
        });
    },

    renderIncomingPopup: function () {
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
            this.ui.text('BTN_POP_ACCEPT_ONCE', 'Accept Once'),
            this.ui.text('BTN_POP_ACCEPT_TRUST', 'Accept & Trust'),
            this.ui.text('BTN_POP_DECLINE', 'Decline')
        ]);
    }
};
