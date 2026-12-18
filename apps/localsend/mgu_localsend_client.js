'use strict';
/**
 * SPDX-License-Identifier: MIT
 * Copyright (c) 2026 chyiz
 *
 * mgu_localsend_client.js - Zero-dependency Node 8.16.2 client for mgu-localsend.
 *
 * Embed this single file in any BMW MGU OAP app (open-source or proprietary) to
 * integrate LocalSend wireless file sharing over car Wi-Fi.
 *
 * Strict ES2017 / Node 8 compatible: no optional chaining, no ??, no object spread.
 */
var net = require('net');
var fs = require('fs');
var EventEmitter = require('events');

var DEFAULT_SOCK = process.env.MGU_LOCALSEND_SOCK || '/run/mgu-localsend/localsend.sock';
var DEFAULT_TIMEOUT_MS = 8000;
var RECONNECT_MS = 3000;

function makeRid(seq) {
    return 'r' + seq + '_' + Date.now().toString(36);
}

function parseSemver(v) {
    var m = /^v?(\d+)\.(\d+)\.(\d+)/.exec(String(v || '').trim());
    if (!m) return null;
    return [parseInt(m[1], 10), parseInt(m[2], 10), parseInt(m[3], 10)];
}

/**
 * Compares two X.Y.Z semver strings. Returns -1, 0, or 1.
 * Returns -1 if either input is not a valid semver string.
 */
function compareSemver(a, b) {
    var pa = parseSemver(a);
    var pb = parseSemver(b);
    if (!pa || !pb) return -1;
    for (var i = 0; i < 3; i++) {
        if (pa[i] !== pb[i]) return pa[i] < pb[i] ? -1 : 1;
    }
    return 0;
}

/**
 * Returns true when version >= minVersion (or when minVersion is empty).
 */
function meetsMinVersion(version, minVersion) {
    if (!minVersion) return true;
    return compareSemver(version, minVersion) >= 0;
}

/**
 * Persistent auto-reconnecting client for interactive send or receive sessions.
 * Call close() when done so the on-demand daemon can idle-exit cleanly.
 */
class LocalSendClient extends EventEmitter {
    constructor(opts) {
        super();
        opts = opts || {};
        this.socketPath = opts.socketPath || DEFAULT_SOCK;
        this.connectFn = typeof opts.connectFn === 'function' ? opts.connectFn : null;
        this.autoReconnect = opts.autoReconnect !== false;
        this.reconnectMs = opts.reconnectMs || RECONNECT_MS;
        this.timeoutMs = opts.timeoutMs || DEFAULT_TIMEOUT_MS;

        this.sock = null;
        this.connected = false;
        this.closed = false;
        this.state = null;
        this.lastError = '';
        this._buf = '';
        this._seq = 0;
        this._pending = Object.create(null);
        this._reconnectTimer = null;
    }

    start() {
        if (this.closed || this.sock) return;
        this._connect();
    }

    close() {
        this.closed = true;
        if (this._reconnectTimer) {
            clearTimeout(this._reconnectTimer);
            this._reconnectTimer = null;
        }
        this._rejectAll(new Error('client closed'));
        if (this.sock) {
            try { this.sock.destroy(); } catch (e) {}
            this.sock = null;
        }
        this.connected = false;
    }

    _connect() {
        if (this.closed || this.sock) return;
        var self = this;
        var s;
        try {
            s = this.connectFn ? this.connectFn(this.socketPath) : net.createConnection(this.socketPath);
        } catch (err) {
            this.lastError = (err && (err.code || err.message)) || 'connect error';
            this._scheduleReconnect();
            return;
        }
        this.sock = s;
        this._buf = '';
        if (typeof s.setEncoding === 'function') {
            s.setEncoding('utf8');
        }

        var onConnect = function () {
            if (self.sock !== s) return;
            self.connected = true;
            self.lastError = '';
            self.emit('connected');
            self.request('state').then(function (resp) {
                if (resp && resp.state) {
                    self.state = resp.state;
                    self.emit('state', self.state);
                }
            }).catch(function () {});
        };

        if (s._alreadyConnected) {
            setImmediate(onConnect);
        } else {
            s.on('connect', onConnect);
        }

        s.on('data', function (chunk) {
            if (self.sock !== s) return;
            self._onData(typeof chunk === 'string' ? chunk : chunk.toString('utf8'));
        });

        s.on('error', function (err) {
            if (self.sock !== s) return;
            self.lastError = (err && (err.code || err.message)) || 'socket error';
            self.emit('socketError', err);
        });

        s.on('close', function () {
            if (self.sock !== s) return;
            var wasConnected = self.connected;
            self.sock = null;
            self.connected = false;
            self._buf = '';
            self._rejectAll(new Error(self.lastError || 'connection closed'));
            if (wasConnected) {
                self.emit('disconnected');
            }
            self._scheduleReconnect();
        });
    }

    _scheduleReconnect() {
        if (this.closed || !this.autoReconnect || this._reconnectTimer) return;
        var self = this;
        this._reconnectTimer = setTimeout(function () {
            self._reconnectTimer = null;
            self._connect();
        }, this.reconnectMs);
        if (this._reconnectTimer.unref) {
            this._reconnectTimer.unref();
        }
    }

    _onData(chunk) {
        this._buf += chunk;
        if (this._buf.length > 512 * 1024) {
            this._buf = '';
            return;
        }
        var nl;
        while ((nl = this._buf.indexOf('\n')) >= 0) {
            var line = this._buf.slice(0, nl).trim();
            this._buf = this._buf.slice(nl + 1);
            if (!line) continue;
            var msg;
            try {
                msg = JSON.parse(line);
            } catch (e) {
                continue;
            }
            this._handleMessage(msg);
        }
    }

    _handleMessage(msg) {
        if (!msg || typeof msg !== 'object') return;
        if (msg.type === 'reply' && msg.rid && this._pending[msg.rid]) {
            var entry = this._pending[msg.rid];
            delete this._pending[msg.rid];
            clearTimeout(entry.timer);
            if (msg.state) {
                this.state = msg.state;
                this.emit('state', this.state);
            }
            if (msg.ok) {
                entry.resolve(msg);
            } else {
                var err = new Error(msg.error || 'request failed');
                err.status = msg.status || 0;
                entry.reject(err);
            }
            return;
        }
        if (msg.type === 'state' && msg.state) {
            this.state = msg.state;
            this.emit('state', this.state);
            return;
        }
        if (msg.type === 'transfer_done') {
            this.emit('transfer_done', msg);
            return;
        }
        if (msg.type === 'receive_revoked') {
            this.emit('receive_revoked', msg);
        }
    }

    _rejectAll(err) {
        var keys = Object.keys(this._pending);
        for (var i = 0; i < keys.length; i++) {
            var entry = this._pending[keys[i]];
            clearTimeout(entry.timer);
            entry.reject(err);
        }
        this._pending = Object.create(null);
    }

    request(op, params, timeoutMs) {
        var self = this;
        return new Promise(function (resolve, reject) {
            if (self.closed) {
                reject(new Error('client is closed'));
                return;
            }
            if (!self.sock || !self.connected) {
                reject(new Error('LocalSend service is not running'));
                return;
            }
            self._seq += 1;
            var rid = makeRid(self._seq);
            var payload = Object.assign({}, params || {}, { op: op, rid: rid });
            var timer = setTimeout(function () {
                if (self._pending[rid]) {
                    delete self._pending[rid];
                    reject(new Error('request timed out'));
                }
            }, timeoutMs || self.timeoutMs);
            if (timer.unref) timer.unref();

            self._pending[rid] = { resolve: resolve, reject: reject, timer: timer };
            try {
                self.sock.write(JSON.stringify(payload) + '\n');
            } catch (err) {
                clearTimeout(timer);
                delete self._pending[rid];
                reject(err);
            }
        });
    }

    // --- Discovery & Outbound Send ---
    ping() { return this.request('ping'); }
    getState() { return this.request('state'); }
    startDiscovery(durationSec) {
        var p = {};
        if (durationSec) p.durationSec = durationSec;
        return this.request('start_discovery', p);
    }
    stopDiscovery() { return this.request('stop_discovery'); }
    refreshPeers() { return this.request('refresh_peers'); }

    sendFile(peerId, filePath, meta) {
        meta = meta || {};
        return this.request('send_file', {
            peerId: peerId || '',
            path: filePath,
            title: meta.title || '',
            mimeType: meta.mimeType || ''
        });
    }

    sendMultipleFiles(peerId, files) {
        var list = Array.isArray(files) ? files.map(function (f) {
            if (typeof f === 'string') return { path: f, title: '', mimeType: '' };
            return {
                path: (f && f.path) || '',
                title: (f && f.title) || '',
                mimeType: (f && f.mimeType) || ''
            };
        }) : [];
        return this.request('send_multiple_files', {
            peerId: peerId || '',
            files: list
        });
    }

    cancelTransfer() { return this.request('cancel_transfer'); }

    // --- Exclusive Per-App Receive ---
    startReceive(opts) {
        opts = opts || {};
        var p = {};
        if (opts.durationSec) p.durationSec = opts.durationSec;
        if (opts.destSubdir) p.destSubdir = opts.destSubdir;
        if (opts.appName) p.appName = opts.appName;
        if (Array.isArray(opts.acceptExtensions) && opts.acceptExtensions.length) {
            p.acceptExtensions = opts.acceptExtensions;
        }
        if (opts.maxFileBytes) p.maxFileBytes = opts.maxFileBytes;
        if (opts.maxFiles) p.maxFiles = opts.maxFiles;
        if (typeof opts.allowAutoAccept === 'boolean') {
            p.allowAutoAccept = opts.allowAutoAccept;
        }
        return this.request('start_receive', p);
    }

    stopReceive(opts) {
        opts = opts || {};
        return this.request('stop_receive', { ifIdle: !!opts.ifIdle });
    }

    respondIncoming(transferId, accept) {
        return this.request('respond_incoming', {
            transferId: transferId || '',
            accept: !!accept
        });
    }

    // --- Car Identity & Per-App Trust ---
    setAlias(alias) { return this.request('set_alias', { alias: String(alias || '') }); }
    newRandomName() { return this.request('new_random_name'); }
    setAutoAccept(enabled) { return this.request('set_auto_accept', { autoAcceptTrusted: !!enabled }); }
    forgetTrusted(fingerprint) { return this.request('forget_trusted', { fingerprint: fingerprint }); }

    // --- Session Diagnostics (restricted by daemon SO_PEERCRED to standalone localsend app) ---
    debugStatus() { return this.request('debug_status'); }
    debugForceReset() { return this.request('debug_force_reset'); }
    setDebugLog(enabled) { return this.request('set_debug_log', { debugLog: !!enabled }); }
    getDebugLog() { return this.request('debug_get_log'); }
}

/**
 * One-shot helper for apps: opens a transient connection, runs a single request,
 * and closes immediately so mgu-localsend can idle-exit.
 */
function oneShot(op, params, opts) {
    opts = opts || {};
    var timeoutMs = opts.timeoutMs || 5000;
    return new Promise(function (resolve, reject) {
        var client = new LocalSendClient({
            socketPath: opts.socketPath || DEFAULT_SOCK,
            connectFn: opts.connectFn,
            autoReconnect: false,
            timeoutMs: timeoutMs
        });
        var settled = false;
        function finish(err, val) {
            if (settled) return;
            settled = true;
            clearTimeout(timer);
            client.close();
            if (err) reject(err);
            else resolve(val);
        }
        var timer = setTimeout(function () {
            finish(new Error('LocalSend service timed out'));
        }, timeoutMs);
        if (timer.unref) timer.unref();

        client.on('socketError', function (err) {
            finish(err);
        });
        client.on('connected', function () {
            client.request(op, params, timeoutMs).then(function (resp) {
                finish(null, resp);
            }).catch(function (err) {
                finish(err);
            });
        });
        client.start();
    });
}

/**
 * Probes mgu-localsend availability and checks its reported version against opts.minVersion.
 * Never throws; resolves to { available: boolean, version: string, compatible: boolean }.
 */
function probeService(opts) {
    opts = opts || {};
    var minVersion = opts.minVersion || '';
    var sockPath = opts.socketPath || DEFAULT_SOCK;
    if (!opts.connectFn) {
        try {
            if (!fs.existsSync(sockPath)) {
                return Promise.resolve({ available: false, version: '', compatible: false });
            }
        } catch (e) {
            return Promise.resolve({ available: false, version: '', compatible: false });
        }
    }
    return oneShot('ping', {}, Object.assign({}, opts, { timeoutMs: opts.timeoutMs || 1500 }))
        .then(function (resp) {
            if (!resp || !resp.ok) {
                return { available: false, version: '', compatible: false };
            }
            var ver = String(resp.version || (resp.state && resp.state.version) || '');
            return {
                available: true,
                version: ver,
                compatible: meetsMinVersion(ver, minVersion)
            };
        })
        .catch(function () {
            return { available: false, version: '', compatible: false };
        });
}

/**
 * Checks whether mgu-localsend is installed, responsive, and satisfies optional opts.minVersion.
 * Never throws; resolves to boolean.
 */
function isAvailable(opts) {
    return probeService(opts).then(function (info) {
        return !!(info.available && info.compatible);
    });
}

function quickSend(filePath, meta, opts) {
    meta = meta || {};
    return oneShot('send_file', {
        peerId: meta.peerId || '',
        path: filePath,
        title: meta.title || '',
        mimeType: meta.mimeType || ''
    }, opts);
}

function quickSendMultiple(files, meta, opts) {
    meta = meta || {};
    var list = Array.isArray(files) ? files.map(function (f) {
        if (typeof f === 'string') return { path: f, title: '', mimeType: '' };
        return {
            path: (f && f.path) || '',
            title: (f && f.title) || '',
            mimeType: (f && f.mimeType) || ''
        };
    }) : [];
    return oneShot('send_multiple_files', {
        peerId: meta.peerId || '',
        files: list
    }, opts);
}

module.exports = {
    DEFAULT_SOCK: DEFAULT_SOCK,
    LocalSendClient: LocalSendClient,
    compareSemver: compareSemver,
    meetsMinVersion: meetsMinVersion,
    oneShot: oneShot,
    probeService: probeService,
    isAvailable: isAvailable,
    quickSend: quickSend,
    quickSendMultiple: quickSendMultiple
};
