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
                var firstFile = (ev.files && ev.files[0] && ev.files[0].fileName) || tr.currentFile || this.t('common.file', 'file');
                var msg = count === 1
                    ? this.t('rcv.savedOne', 'Saved {0} to Received Files', firstFile)
                    : this.t('rcv.savedMany', 'Saved {0} files to Received Files', count);
                this.log.info('Receive complete: count=' + count + ' bytes=' + (tr.bytesTotal || 0) + ' from=' + (tr.peerAlias || 'device'));
                this.setReceiveNotice(msg);
                this.showStatusPopup(
                    count > 1
                        ? this.t('rcv.popup.filesReceived', 'Files Received')
                        : this.t('rcv.popup.fileReceived', 'File Received'),
                    msg
                );
            } else if (tr.state === 'partial') {
                if (Array.isArray(ev.files) && ev.files.length) {
                    this.files.recordDelivered(ev.files);
                }
                this.refreshLocalStorage();
                var pDone = (ev.files && ev.files.length) || Number(tr.filesDone) || 0;
                var pTotal = Number(tr.filesTotal) || pDone;
                var pMsg = pDone > 0
                    ? this.t('rcv.savedPartial', 'Saved {0} of {1} files. Some files could not be received.', pDone, pTotal)
                    : this.errText('partial');
                this.log.warn('Receive partial: done=' + pDone + '/' + pTotal + ' err=' + (tr.error || errCode));
                this.setReceiveNotice(pMsg);
                this.showStatusPopup(this.t('rcv.popup.partial', 'Transfer Partially Complete'), pMsg);
            } else if (tr.state === 'cancelled') {
                this.log.info('Receive cancelled');
                this.setReceiveNotice(this.errText('cancelled'));
            } else if (tr.error || errCode) {
                this.log.warn('Receive failed: code=' + errCode + ' detail=' + (tr.error || ''));
                this.setReceiveNotice(this.errText(errCode || 'delivery_failed'));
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
                var peerLabel = tr.peerAlias || this.t('common.device', 'device');
                var fileLabel = tr.currentFile || this.t('common.file', 'file');
                var okMsg = outCount > 1
                    ? this.t('rcv.sentMany', 'Sent {0} files to {1}', outCount, peerLabel)
                    : this.t('rcv.sentOne', 'Sent {0} to {1}', fileLabel, peerLabel);
                this.log.info('Send complete: files=' + outCount + ' bytes=' + (tr.bytesTotal || 0) + ' to=' + (tr.peerAlias || 'device'));
                this.setSendNotice(okMsg);
                this.showStatusPopup(
                    outCount > 1
                        ? this.t('rcv.popup.filesSent', 'Files Sent')
                        : this.t('rcv.popup.fileSent', 'File Sent'),
                    okMsg
                );
            } else if (tr.state === 'cancelled') {
                this.log.info('Send cancelled');
                this.setSendNotice(this.errText('cancelled'));
            } else if (tr.error || errCode) {
                this.log.warn('Send failed: code=' + errCode + ' detail=' + (tr.error || ''));
                this.setSendNotice(this.errText(errCode || 'peer_unreachable'));
            }
        }
        this.render();
    },

    onToggleReceive: function () {
        var self = this;
        if (!this.connected) {
            this.setReceiveNotice(this.errText('service_unavailable'));
            this.renderMain();
            return Promise.resolve();
        }
        if (this.isDaemonIncompatible()) {
            this.setReceiveNotice(this.t('rcv.notice.updateRequired', 'Update MGU LocalSend Service in MGU Store to receive files.'));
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
                self.setReceiveNotice(self.errText(err));
                self.render();
            });
        }
        if (st && st.busy) {
            this.setReceiveNotice(this.errText('busy'));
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
            self.setReceiveNotice(self.errText(err));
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
            if (!accept) self.setReceiveNotice(self.t('rcv.notice.declined', 'Incoming transfer declined'));
            self.render();
        }).catch(function (err) {
            self.setReceiveNotice(self.errText(err));
            self.render();
        });
    },

    onCancelTransfer: function () {
        var self = this;
        if (!this.connected) return Promise.resolve();
        return this.client.cancelTransfer().then(function () {
            self.render();
        }).catch(function (err) {
            if (self.activeTab === 'send') self.setSendNotice(self.errText(err));
            else self.setReceiveNotice(self.errText(err));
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

        this._setText('RCV_HDR', this.t('rcv.hdr', 'Receive'));
        if (!this.connected || !st) {
            this._setText('RCV_STATUS', this.t('rcv.status.unavailable', 'Service unavailable'));
            this._setText('RCV_HINT', this.t('rcv.hint.unavailable', 'Install or restart LocalSend Service in MGU Store to share files.'));
            this._setCells('BTN_TOGGLE_RCV', {
                Text1stRow: this.t('rcv.btn.start', 'Start Receiving'),
                Text2ndRow: this.t('rcv.btn.subUnavailable', 'Service unavailable')
            });
            ui.visible('BTN_OPEN_INCOMING', false);
            ui.visible('BTN_CANCEL_RCV', false);
        } else if (this.isDaemonIncompatible()) {
            this._setText('RCV_STATUS', this.t('rcv.status.updateRequired', 'Service update required'));
            this._setText('RCV_HINT', this.t('rcv.notice.updateRequired', 'Update MGU LocalSend Service in MGU Store to receive files.'));
            this._setCells('BTN_TOGGLE_RCV', {
                Text1stRow: this.t('rcv.btn.start', 'Start Receiving'),
                Text2ndRow: this.t('rcv.btn.subUpdateRequired', 'Update required in MGU Store')
            });
            ui.visible('BTN_OPEN_INCOMING', false);
            ui.visible('BTN_CANCEL_RCV', false);
        } else {
            var lang = this.activeLang();
            var alias = st.alias || this.t('common.myBmw', 'My BMW');
            var timerStr = formatTimerLabel(this.getAutoOffSec(), lang);
            var isReceiving = !!(st.receiving && st.receiveOwner === 'self');
            var isDraining = !!(st.draining && st.receiveOwner === 'self');

            if (isReceiving) {
                var remSec = this.getRemainingReceiveSec();
                var statusTxt = remSec > 0
                    ? this.t('rcv.status.discoverableCd', 'Discoverable ({0} left)  -  Car name: {1}', formatCountdown(remSec), alias)
                    : this.t('rcv.status.discoverable', 'Discoverable  -  Car name: {0}', alias);
                this._setText('RCV_STATUS', statusTxt);
                if (incomingTr) {
                    this._setText('RCV_HINT', this.t(
                        'rcv.hint.receivingFile',
                        'Receiving {0} from {1} ({2}%)',
                        incomingTr.currentFile || this.t('common.file', 'file'),
                        incomingTr.peerAlias || this.t('common.device', 'device'),
                        incomingTr.percent || 0
                    ));
                } else if (rcvNotice) {
                    this._setText('RCV_HINT', rcvNotice);
                } else {
                    this._setText('RCV_HINT', this.t(
                        'rcv.hint.discoverable',
                        'Open LocalSend on your phone or laptop on car Wi-Fi and choose {0}.',
                        alias
                    ));
                }
                this._setCells('BTN_TOGGLE_RCV', {
                    Text1stRow: this.t('rcv.btn.stop', 'Stop Receiving'),
                    Text2ndRow: this.t('rcv.btn.subGoOffline', 'Go offline now')
                });
            } else if (isDraining) {
                this._setText('RCV_STATUS', this.t('rcv.status.draining', 'Finishing transfer  -  Car name: {0}', alias));
                if (incomingTr) {
                    this._setText('RCV_HINT', this.t(
                        'rcv.hint.receivingFile',
                        'Receiving {0} from {1} ({2}%)',
                        incomingTr.currentFile || this.t('common.file', 'file'),
                        incomingTr.peerAlias || this.t('common.device', 'device'),
                        incomingTr.percent || 0
                    ));
                } else {
                    this._setText('RCV_HINT', this.t('rcv.hint.draining', 'Completing active file transfer...'));
                }
                this._setCells('BTN_TOGGLE_RCV', {
                    Text1stRow: this.t('rcv.btn.stop', 'Stop Receiving'),
                    Text2ndRow: this.t('rcv.btn.subCancelOffline', 'Cancel transfer and go offline')
                });
            } else {
                this._setText('RCV_STATUS', st.busy
                    ? this.t('rcv.status.busy', 'Busy  -  Car name: {0}', alias)
                    : this.t('rcv.status.offline', 'Offline  -  Car name: {0}', alias));
                if (rcvNotice) {
                    this._setText('RCV_HINT', rcvNotice);
                } else if (st.busy) {
                    this._setText('RCV_HINT', this.t('rcv.hint.busy', 'Another app is currently transferring files. Wait for it to finish before receiving.'));
                } else if (st.receiveOwner === 'other') {
                    this._setText('RCV_HINT', this.t('rcv.hint.otherOwner', 'Another app is waiting to receive files. Start receiving here to switch to MGU LocalSend.'));
                } else {
                    this._setText('RCV_HINT', this.t('rcv.hint.offline', 'Turn on receiving when ready to accept files. Turns off automatically after {0}.', timerStr));
                }
                this._setCells('BTN_TOGGLE_RCV', {
                    Text1stRow: this.t('rcv.btn.start', 'Start Receiving'),
                    Text2ndRow: st.busy
                        ? this.t('rcv.btn.subBusy', 'Unavailable during another transfer')
                        : (st.receiveOwner === 'other'
                            ? this.t('rcv.btn.subSwitchHere', 'Switch receiving here for {0}', timerStr)
                            : this.t('rcv.btn.subDiscoverableFor', 'Discoverable for {0}', timerStr))
                });
            }

            ui.visible('BTN_OPEN_INCOMING', !!pend);
            if (pend) {
                var fc = pend.totalFiles || 1;
                var sizeText = formatBytes(pend.totalBytes);
                this._setCells('BTN_OPEN_INCOMING', {
                    Text1stRow: this.t('rcv.incoming.title', 'Incoming Transfer from {0}', pend.senderAlias || this.t('common.deviceCap', 'Device')),
                    Text2ndRow: fc === 1
                        ? this.t('rcv.incoming.subOne', '1 file ({0}) - Open', sizeText)
                        : this.t('rcv.incoming.subMany', '{0} files ({1}) - Open', fc, sizeText)
                });
            }

            ui.visible('BTN_CANCEL_RCV', !!incomingTr);
            if (incomingTr) {
                this._setText('BTN_CANCEL_RCV', this.t('btn.cancelTransfer', 'Cancel Transfer'));
            }
        }

        this._setCells('BTN_RECEIVED_FILES', {
            Text1stRow: this.t('rcv.files.title', 'Received Files'),
            Text2ndRow: inCount > 0
                ? (inCount === 1
                    ? this.t('rcv.files.subOne', '1 file - {0}', formatBytes(inBytes))
                    : this.t('rcv.files.subMany', '{0} files - {1}', inCount, formatBytes(inBytes)))
                : this.t('rcv.files.subEmpty', 'No received files yet')
        });
    },

    renderIncomingPopup: function () {
        var pend = this.state && this.state.pendingIncoming;
        if (!pend) return Promise.resolve();
        var files = pend.files || [];
        var names = files.slice(0, 2).map(function (f) { return f.fileName; }).join(', ');
        if (files.length > 2) {
            names += this.t('rcv.popup.moreFiles', ' +{0} more', files.length - 2);
        }
        var count = pend.totalFiles || files.length || 1;
        var sender = pend.senderAlias || this.t('common.nearbyDevice', 'A nearby device');
        var suffix = names ? this.t('rcv.popup.fileListSuffix', ': {0}', names) : '';
        var sizeStr = formatBytes(pend.totalBytes);
        var body = count === 1
            ? this.t('rcv.popup.bodyOne', '{0} wants to send 1 file ({1}){2}', sender, sizeStr, suffix)
            : this.t('rcv.popup.bodyMany', '{0} wants to send {1} files ({2}){3}', sender, count, sizeStr, suffix);
        return Promise.all([
            this._setText('POP_TITLE', this.t('rcv.popup.title', 'Incoming Transfer'), { force: true }),
            this._setText('POP_BODY', body, { force: true }),
            this._setText('BTN_POP_ACCEPT_ONCE', this.t('rcv.popup.acceptOnce', 'Accept Once'), { force: true }),
            this._setText('BTN_POP_ACCEPT_TRUST', this.t('rcv.popup.acceptTrust', 'Accept & Trust'), { force: true }),
            this._setText('BTN_POP_DECLINE', this.t('rcv.popup.decline', 'Decline'), { force: true })
        ]);
    }
};
