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
var friendlyError = helpers.friendlyError;

module.exports = {
    startSendDiscovery: function () {
        var self = this;
        if (!this.connected) return Promise.resolve();
        if (this.isDaemonIncompatible()) {
            this.setSendNotice('Update MGU LocalSend Service in MGU Store to send files.');
            this.renderMain();
            return Promise.resolve();
        }
        this.sendDiscoveryLease = true;
        return this.client.startDiscovery(180).then(function () {
            self.render();
        }).catch(function (err) {
            self.sendDiscoveryLease = false;
            self.setSendNotice(friendlyError(err));
            self.render();
        });
    },

    onRefreshPeers: function () {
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
        return this.client.refreshPeers().then(function () {
            self.renderMain();
        }).catch(function (err) {
            self.setSendNotice(friendlyError(err));
            self.renderMain();
        });
    },

    onPeerClick: function (idx) {
        var self = this;
        var peers = (this.state && this.state.peers) || [];
        var peer = peers[idx];
        if (!peer) return Promise.resolve();
        if (!this.sendSelection) {
            this.setSendNotice('Select a file from USB Drive or Received Files first.');
            this.renderMain();
            return Promise.resolve();
        }
        if (this.state && (this.state.activeTransfer || this.state.busy)) {
            this.setSendNotice('Another transfer is in progress. Wait for it to finish and try again.');
            this.renderMain();
            return Promise.resolve();
        }
        var sel = this.sendSelection;
        this.ownOutboundSend = true;
        this.setSendNotice('Sending ' + sel.name + ' to ' + peer.alias + '...');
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
            self.setSendNotice(friendlyError(err));
            self.renderMain();
        });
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

        var inCount = this.inboxItems.length;
        var sndNotice = Date.now() < this.sendNoticeUntil ? this.sendNotice : '';
        var tr = st && st.activeTransfer;
        var outgoingTr = tr && tr.direction === 'out' ? tr : null;

        ui.text('SND_SEL_HDR', 'Selection');

        ui.visible('SND_SELECTED', !!this.sendSelection);
        if (this.sendSelection) {
            ui.text('SND_SELECTED', 'Selected: ' + this.sendSelection.name +
                ' (' + formatBytes(this.sendSelection.size) + ' - ' + this.sendSelection.sourceLabel + ')');
        }

        var drives = this.usbDrives || [];
        ui.cells('BTN_PICK_USB', 0, {
            Text1stRow: 'Select from USB Drive',
            Text2ndRow: drives.length > 0
                ? (drives.length === 1 ? 'Browse ' + drives[0].name : drives.length + ' USB drives connected')
                : 'No USB drive inserted'
        });

        ui.cells('BTN_PICK_RCV', 0, {
            Text1stRow: 'Select from Received Files',
            Text2ndRow: inCount > 0
                ? inCount + (inCount === 1 ? ' file available' : ' files available')
                : 'No received files yet'
        });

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
        } else if (st && st.busy) {
            statusLine = 'Another transfer is in progress. Wait for it to finish before sending.';
        }
        ui.visible('SND_TR_STATUS', !!statusLine);
        if (statusLine) ui.text('SND_TR_STATUS', statusLine);
        ui.visible('BTN_SND_CANCEL', !!outgoingTr);

        ui.visible('SND_PEER_EMPTY', peers.length === 0);
        if (peers.length === 0) {
            ui.text('SND_PEER_EMPTY', !this.connected
                ? 'LocalSend Service is unavailable.'
                : (this.isDaemonIncompatible()
                    ? 'Update MGU LocalSend Service in MGU Store to send files.'
                    : 'No nearby devices found. Open LocalSend on your phone or laptop on car Wi-Fi.'));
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
    }
};
