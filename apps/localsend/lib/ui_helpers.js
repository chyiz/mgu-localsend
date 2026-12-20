'use strict';
/**
 * lib/ui_helpers.js - Shared UI formatting helpers and error-code copy table.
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
    if (peer.protocol === 'http') parts.push('Not encrypted');
    if (peer.trusted) parts.push('Trusted');
    return parts.length ? parts.join(' - ') : 'Nearby device';
}

var ERROR_MESSAGES = {
    network_unavailable: 'Connect your phone to CarPlay or car Wi-Fi first.',
    wifi_unavailable: 'Connect your phone to CarPlay or car Wi-Fi first.',
    network_start_failed: 'Connect your phone to CarPlay or car Wi-Fi first.',
    peer_declined: 'Transfer was declined on the receiving device.',
    declined: 'Transfer was declined on the receiving device.',
    peer_busy: 'The receiving device is busy with another transfer.',
    busy: 'Another transfer is in progress. Wait for it to finish and try again.',
    pin_required: 'The receiving device requires a PIN.',
    checksum_mismatch: 'File transfer could not be verified. Please try again.',
    verify_failed: 'File transfer could not be verified. Please try again.',
    tls_mismatch: 'Could not verify the receiving device. Refresh nearby devices and try again.',
    insecure_peer: 'Enable encryption in LocalSend on the receiving device to send files.',
    peer_unavailable: 'Device is no longer available. Refresh nearby devices and try again.',
    peer_unreachable: 'Could not reach the receiving device. Check that it is on car Wi-Fi.',
    peer_error: 'The receiving device could not accept the transfer.',
    rate_limited: 'Too many requests right now. Wait a moment and try again.',
    disk_full: 'Not enough storage space left on the car. Remove saved files in Settings.',
    no_space: 'Not enough storage space left on the car. Remove saved files in Settings.',
    delivery_failed: 'Could not save the received file. Please try again.',
    partial: 'Some files could not be received. Please try again.',
    cancelled: 'Transfer cancelled.',
    transfer_expired: 'Incoming transfer request timed out.',
    prompt_expired: 'Incoming transfer request timed out.',
    timeout: 'Transfer timed out. Please try again.',
    service_unavailable: 'LocalSend Service is unavailable. Check MGU Store.',
    disconnected: 'LocalSend Service is unavailable. Check MGU Store.',
    protocol_error: 'LocalSend Service is unavailable. Check MGU Store.',
    forbidden: 'This action is not available right now.',
    not_owner: 'This action is not available right now.',
    usb_read_only: 'The USB drive is read-only or write-protected.',
    usb_no_space: 'Not enough free space on the USB drive.',
    usb_not_found: 'Insert a USB drive first to copy this file.',
    usb_copy_failed: 'Could not copy file to the USB drive.',
    file_not_found: 'This file is no longer available.',
    file_unreadable: 'File could not be read.',
    ENOENT: 'LocalSend Service is unavailable. Check MGU Store.',
    ECONNREFUSED: 'LocalSend Service is unavailable. Check MGU Store.',
    ECONNRESET: 'LocalSend Service is unavailable. Check MGU Store.',
    EPIPE: 'LocalSend Service is unavailable. Check MGU Store.',
    ENOSPC: 'Not enough storage space left on the car. Remove saved files in Settings.',
    EROFS: 'The USB drive is read-only or write-protected.'
};

function friendlyError(err) {
    if (!err) return 'Something went wrong. Please try again.';
    var code = '';
    if (typeof err === 'string') {
        code = err;
    } else if (typeof err === 'object') {
        code = err.code || err.errorCode || '';
    }
    if (code && Object.prototype.hasOwnProperty.call(ERROR_MESSAGES, code)) {
        return ERROR_MESSAGES[code];
    }
    if (typeof err === 'object') {
        if (err.status === 409) return ERROR_MESSAGES.busy;
        if (err.status === 403) return ERROR_MESSAGES.forbidden;
        if (err.status === 429) return ERROR_MESSAGES.rate_limited;
        if (err.status === 503) return ERROR_MESSAGES.network_unavailable;
    }
    return 'Something went wrong. Please try again.';
}

module.exports = {
    PAGE_SIZE: PAGE_SIZE,
    PEER_SLOTS: PEER_SLOTS,
    TRUSTED_SLOTS: TRUSTED_SLOTS,
    TIMER_CHOICES: TIMER_CHOICES,
    ERROR_MESSAGES: ERROR_MESSAGES,
    formatBytes: formatBytes,
    formatCountdown: formatCountdown,
    formatTimerLabel: formatTimerLabel,
    peerSubtitle: peerSubtitle,
    friendlyError: friendlyError
};
