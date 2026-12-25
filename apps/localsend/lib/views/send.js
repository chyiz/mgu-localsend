'use strict';
/**
 * lib/views/send.js - Send tab discovery, peer dispatch, and pane renderer.
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var helpers = require('../ui_helpers');
var PEER_SLOTS = helpers.PEER_SLOTS;
var formatBytes = helpers.formatBytes;
var peerSubtitle = helpers.peerSubtitle;

module.exports = {
    startSendDiscovery: function () {
        var self = this;
        if (!this.connected) return Promise.resolve();
        if (this.isDaemonIncompatible()) {
            this.setSendNotice(this.t('snd.notice.updateRequired', 'Update MGU LocalSend Service in MGU Store to send files.'));
            this.renderMain();
            return Promise.resolve();
        }
        this.sendDiscoveryLease = true;
        return this.client.startDiscovery(180).then(function () {
            self.render();
        }).catch(function (err) {
            self.sendDiscoveryLease = false;
            self.setSendNotice(self.errText(err));
            self.render();
        });
    },

    onRefreshPeers: function () {
        var self = this;
        if (!this.connected) {
            this.setSendNotice(this.errText('service_unavailable'));
            this.renderMain();
            return Promise.resolve();
        }
        if (!this.state || !this.state.active) {
            return this.startSendDiscovery();
        }
        this.setSendNotice(this.t('snd.notice.searching', 'Searching for nearby devices...'));
        this.renderMain();
        return this.client.refreshPeers().then(function () {
            self.renderMain();
        }).catch(function (err) {
            self.setSendNotice(self.errText(err));
            self.renderMain();
        });
    },

    onPeerClick: function (idx) {
        var self = this;
        var peers = (this.state && this.state.peers) || [];
        var peer = peers[idx];
        if (!peer) return Promise.resolve();
        if (!this.sendSelection) {
            this.setSendNotice(this.t('snd.notice.pickFirst', 'Select a file from USB Drive or Received Files first.'));
            this.renderMain();
            return Promise.resolve();
        }
        if (this.state && (this.state.activeTransfer || this.state.busy)) {
            this.setSendNotice(this.errText('busy'));
            this.renderMain();
            return Promise.resolve();
        }
        var sel = this.sendSelection;
        this.ownOutboundSend = true;
        this.setSendNotice(this.t('snd.notice.sending', 'Sending {0} to {1}...', sel.name, peer.alias || peer.ip || this.t('common.device', 'device')));
        this.renderMain();

        this.log.info('Starting send: file=' + sel.name + ' size=' + (sel.size || 0) + ' peer=' + (peer.alias || peer.id));
        return this.client.sendFile(peer.id, sel.path, { title: sel.name }).then(function () {
            self.renderMain();
        }).catch(function (err) {
            self.ownOutboundSend = false;
            if (err && err.code === 'file_not_found' &&
                self.sendSelection && self.sendSelection.path === sel.path) {
                self.sendSelection = null;
            }
            self.log.warn('sendFile failed: ' + (err && err.message || err) + (err && err.status ? ' status=' + err.status : ''));
            self.setSendNotice(self.errText(err));
            self.renderMain();
        });
    },

    _selectionSourceLabel: function (sel) {
        if (!sel) return '';
        if (sel.sourceType === 'received') return this.t('snd.source.received', 'Received Files');
        if (sel.sourceType === 'usb') return this.t('snd.source.usb', 'USB ({0})', sel.sourceDrive || '');
        if (sel.sourceType === 'diag_log' || sel.isTempLog) return this.t('snd.source.diagLog', 'Diagnostic Log');
        return sel.sourceLabel || '';
    },

    renderSendPane: function (showSnd) {
        var ui = this.ui;
        var st = this.state;

        ui.visible('SND_SEL_HDR', showSnd);
        ui.visible('BTN_PICK_USB', showSnd);
        ui.visible('BTN_PICK_RCV', showSnd);
        ui.visible('SND_SEP', showSnd);
        ui.visible('SND_DEV_HDR', showSnd);
        ui.visible('BTN_SND_REFRESH', showSnd);

        if (!showSnd) {
            ui.visible('SND_SELECTED', false);
            ui.visible('SND_TR_STATUS', false);
            ui.visible('BTN_SND_CANCEL', false);
            ui.visible('SND_PEER_EMPTY', false);
            for (var j = 0; j < PEER_SLOTS; j++) ui.visible('SND_PEER_' + j, false);
            return;
        }

        var lang = this.activeLang();
        var inCount = this.inboxItems.length;
        var sndNotice = Date.now() < this.sendNoticeUntil ? this.sendNotice : '';
        var tr = st && st.activeTransfer;
        var outgoingTr = tr && tr.direction === 'out' ? tr : null;

        this._setText('SND_SEL_HDR', this.t('snd.hdr.selection', 'Selection'));

        ui.visible('SND_SELECTED', !!this.sendSelection);
        if (this.sendSelection) {
            this._setText('SND_SELECTED', this.t(
                'snd.selected',
                'Selected: {0} ({1} - {2})',
                this.sendSelection.name,
                formatBytes(this.sendSelection.size),
                this._selectionSourceLabel(this.sendSelection)
            ));
        }

        var drives = this.usbDrives || [];
        this._setCells('BTN_PICK_USB', {
            Text1stRow: this.t('snd.pickUsb.title', 'Select from USB Drive'),
            Text2ndRow: drives.length > 0
                ? (drives.length === 1
                    ? this.t('snd.pickUsb.browseOne', 'Browse {0}', drives[0].name)
                    : this.t('snd.pickUsb.manyDrives', '{0} USB drives connected', drives.length))
                : this.t('snd.pickUsb.none', 'No USB drive inserted')
        });

        this._setCells('BTN_PICK_RCV', {
            Text1stRow: this.t('snd.pickRcv.title', 'Select from Received Files'),
            Text2ndRow: inCount > 0
                ? (inCount === 1
                    ? this.t('snd.pickRcv.oneAvail', '1 file available')
                    : this.t('snd.pickRcv.manyAvail', '{0} files available', inCount))
                : this.t('rcv.files.subEmpty', 'No received files yet')
        });

        var peers = (st && st.peers) || [];
        this._setText('SND_DEV_HDR', peers.length > 0
            ? this.t('snd.hdr.devicesFound', 'Nearby Devices ({0} found)', peers.length)
            : this.t('snd.hdr.devices', 'Nearby Devices'));

        var statusLine = '';
        if (outgoingTr) {
            if (outgoingTr.state === 'cancelled') {
                statusLine = this.t('snd.status.cancelling', 'Cancelling transfer...');
            } else if (outgoingTr.state === 'waiting') {
                statusLine = this.t('snd.status.waiting', 'Waiting for {0} to accept...', outgoingTr.peerAlias || this.t('common.device', 'device'));
            } else {
                statusLine = this.t(
                    'snd.status.sending',
                    'Sending {0} to {1} ({2}%)',
                    outgoingTr.currentFile || this.t('common.file', 'file'),
                    outgoingTr.peerAlias || this.t('common.device', 'device'),
                    outgoingTr.percent || 0
                );
            }
        } else if (sndNotice) {
            statusLine = sndNotice;
        } else if (st && st.busy) {
            statusLine = this.t('snd.status.busy', 'Another transfer is in progress. Wait for it to finish before sending.');
        }
        ui.visible('SND_TR_STATUS', !!statusLine);
        if (statusLine) this._setText('SND_TR_STATUS', statusLine);
        ui.visible('BTN_SND_CANCEL', !!outgoingTr);
        if (outgoingTr) {
            this._setText('BTN_SND_CANCEL', this.t('btn.cancelTransfer', 'Cancel Transfer'));
        }
        this._setText('BTN_SND_REFRESH', this.t('btn.refreshPeers', 'Refresh Nearby Devices'));

        ui.visible('SND_PEER_EMPTY', peers.length === 0);
        if (peers.length === 0) {
            this._setText('SND_PEER_EMPTY', !this.connected
                ? this.t('snd.empty.unavailable', 'LocalSend Service is unavailable.')
                : (this.isDaemonIncompatible()
                    ? this.t('snd.notice.updateRequired', 'Update MGU LocalSend Service in MGU Store to send files.')
                    : this.t('snd.empty.noneFound', 'No nearby devices found. Open LocalSend on your phone or laptop on car Wi-Fi.')));
        }

        for (var i = 0; i < PEER_SLOTS; i++) {
            var p = peers[i];
            ui.visible('SND_PEER_' + i, !!p);
            if (p) {
                var sub = peerSubtitle(p, lang);
                var actionHint = this.sendSelection
                    ? this.t('snd.peer.tapToSend', 'Tap to send {0}', this.sendSelection.name)
                    : this.t('snd.peer.selectFirst', 'Select a file above first');
                this._setCells('SND_PEER_' + i, {
                    Text1stRow: p.alias || p.ip,
                    Text2ndRow: sub + '  -  ' + actionHint
                });
            }
        }
    }
};
