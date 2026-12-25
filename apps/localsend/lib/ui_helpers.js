'use strict';
/**
 * lib/ui_helpers.js - Shared UI formatting helpers and localized error-code copy table.
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var i18n = require('../i18n');
var tr = i18n.tr;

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

function formatTimerLabel(sec, lang) {
    var m = Math.round((Number(sec) || 300) / 60);
    var l = lang || 'en';
    if (m === 1) return tr(l, 'timer.oneMinute', '1 minute');
    return tr(l, 'timer.nMinutes', '{0} minutes', m);
}

var PEER_TYPE_KEYS = {
    mobile: ['peer.type.mobile', 'Mobile'],
    desktop: ['peer.type.desktop', 'Desktop'],
    web: ['peer.type.web', 'Web'],
    headless: ['peer.type.headless', 'Device'],
    server: ['peer.type.server', 'Server']
};

function peerSubtitle(peer, lang) {
    var l = lang || 'en';
    var parts = [];
    if (peer.deviceModel) {
        parts.push(peer.deviceModel);
    } else if (peer.deviceType) {
        var raw = String(peer.deviceType);
        var lower = raw.toLowerCase();
        if (Object.prototype.hasOwnProperty.call(PEER_TYPE_KEYS, lower)) {
            parts.push(tr(l, PEER_TYPE_KEYS[lower][0], PEER_TYPE_KEYS[lower][1]));
        } else {
            parts.push(raw.charAt(0).toUpperCase() + raw.slice(1));
        }
    }
    if (peer.protocol === 'http') parts.push(tr(l, 'peer.notEncrypted', 'Not encrypted'));
    if (peer.trusted) parts.push(tr(l, 'peer.trusted', 'Trusted'));
    return parts.length ? parts.join(' - ') : tr(l, 'peer.nearby', 'Nearby device');
}

var ERROR_KEY_BY_CODE = {
    network_unavailable: 'err.network_unavailable',
    wifi_unavailable: 'err.network_unavailable',
    network_start_failed: 'err.network_unavailable',
    peer_declined: 'err.peer_declined',
    declined: 'err.peer_declined',
    peer_busy: 'err.peer_busy',
    busy: 'err.busy',
    pin_required: 'err.pin_required',
    checksum_mismatch: 'err.checksum_mismatch',
    verify_failed: 'err.checksum_mismatch',
    tls_mismatch: 'err.tls_mismatch',
    insecure_peer: 'err.insecure_peer',
    peer_unavailable: 'err.peer_unavailable',
    peer_unreachable: 'err.peer_unreachable',
    peer_error: 'err.peer_error',
    rate_limited: 'err.rate_limited',
    disk_full: 'err.disk_full',
    no_space: 'err.disk_full',
    delivery_failed: 'err.delivery_failed',
    partial: 'err.partial',
    cancelled: 'err.cancelled',
    transfer_expired: 'err.transfer_expired',
    prompt_expired: 'err.transfer_expired',
    timeout: 'err.timeout',
    service_unavailable: 'err.service_unavailable',
    disconnected: 'err.service_unavailable',
    protocol_error: 'err.service_unavailable',
    forbidden: 'err.forbidden',
    not_owner: 'err.forbidden',
    usb_read_only: 'err.usb_read_only',
    usb_no_space: 'err.usb_no_space',
    usb_not_found: 'err.usb_not_found',
    usb_copy_failed: 'err.usb_copy_failed',
    file_not_found: 'err.file_not_found',
    file_unreadable: 'err.file_unreadable',
    ENOENT: 'err.service_unavailable',
    ECONNREFUSED: 'err.service_unavailable',
    ECONNRESET: 'err.service_unavailable',
    EPIPE: 'err.service_unavailable',
    ENOSPC: 'err.disk_full',
    EROFS: 'err.usb_read_only'
};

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

function friendlyErrorByCode(code, lang) {
    var l = lang || 'en';
    var key = ERROR_KEY_BY_CODE[code];
    var fallback = ERROR_MESSAGES[code] || 'Something went wrong. Please try again.';
    return key ? tr(l, key, fallback) : tr(l, 'err.generic', 'Something went wrong. Please try again.');
}

function friendlyError(err, lang) {
    var l = lang || 'en';
    if (!err) return tr(l, 'err.generic', 'Something went wrong. Please try again.');
    var code = '';
    if (typeof err === 'string') {
        code = err;
    } else if (typeof err === 'object') {
        code = err.code || err.errorCode || '';
    }
    if (code && Object.prototype.hasOwnProperty.call(ERROR_MESSAGES, code)) {
        return friendlyErrorByCode(code, l);
    }
    if (typeof err === 'object') {
        if (err.status === 409) return friendlyErrorByCode('busy', l);
        if (err.status === 403) return friendlyErrorByCode('forbidden', l);
        if (err.status === 429) return friendlyErrorByCode('rate_limited', l);
        if (err.status === 503) return friendlyErrorByCode('network_unavailable', l);
    }
    return tr(l, 'err.generic', 'Something went wrong. Please try again.');
}

module.exports = {
    PAGE_SIZE: PAGE_SIZE,
    PEER_SLOTS: PEER_SLOTS,
    TRUSTED_SLOTS: TRUSTED_SLOTS,
    TIMER_CHOICES: TIMER_CHOICES,
    ERROR_KEY_BY_CODE: ERROR_KEY_BY_CODE,
    ERROR_MESSAGES: ERROR_MESSAGES,
    formatBytes: formatBytes,
    formatCountdown: formatCountdown,
    formatTimerLabel: formatTimerLabel,
    peerSubtitle: peerSubtitle,
    friendlyError: friendlyError
};
