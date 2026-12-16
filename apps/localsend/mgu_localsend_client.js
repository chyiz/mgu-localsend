'use strict';
/**
 * mgu_localsend_client.js - Zero-dependency Node 8.16.2 client for mgu-localsend.
 *
 * Embed this single file in any BMW MGU OAP app to optionally integrate two-way
 * LocalSend wireless file sharing without requiring mgu-localsend as a hard
 * dependency.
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

/**
 * Persistent auto-reconnecting client for interactive apps (such as the
 * standalone LocalSend app). Call close() when done so the on-demand daemon
 * can idle-exit cleanly.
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
            // Fetch initial snapshot automatically.
            self.request('state').then(function (resp) {
                if (resp && resp.state) {
                    self.state = resp.state;
                    self.emit('state', self.state);
                }
            }).catch(function () {});
        };

        // Custom in-memory streams in tests may already be connected.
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
                entry.reject(new Error(msg.error || 'request failed'));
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

    // --- Convenience methods ---
    ping() { return this.request('ping'); }
    getState() { return this.request('state'); }
    startSharing(durationSec, mode) {
        var p = {};
        if (durationSec) p.durationSec = durationSec;
        if (mode) p.mode = mode;
        return this.request('start_sharing', p);
    }
    stopSharing() { return this.request('stop_sharing'); }
    refreshPeers() { return this.request('refresh_peers'); }
    respondIncoming(transferId, accept) {
        return this.request('respond_incoming', { transferId: transferId, accept: !!accept });
    }
    cancelTransfer() { return this.request('cancel_transfer'); }

    enqueueOutbox(filePath, meta) {
        meta = meta || {};
        return this.request('enqueue_outbox', {
            path: filePath,
            title: meta.title || '',
            mimeType: meta.mimeType || ''
        });
    }
    listOutbox(ext) { return this.request('list_outbox', ext ? { ext: ext } : {}); }
    deleteOutbox(fileId) { return this.request('delete_outbox', { fileId: fileId }); }

    listInbox(ext) { return this.request('list_inbox', ext ? { ext: ext } : {}); }
    deleteInbox(fileId) { return this.request('delete_inbox', { fileId: fileId }); }
    clearInbox() { return this.request('clear_inbox'); }
    clearAll(bucket) { return this.request('clear_all', { bucket: bucket || 'all' }); }
    claimInboxFile(fileId, destRelPath, removeAfter) {
        return this.request('claim_inbox', {
            fileId: fileId,
            destRelPath: destRelPath,
            removeAfter: !!removeAfter
        });
    }
    exportInboxToUsb(fileId, drive) {
        return this.request('export_inbox_usb', { fileId: fileId, drive: drive });
    }

    listUsb() { return this.request('list_usb'); }
    browseUsb(drive, relPath) {
        return this.request('browse_usb', { drive: drive, relPath: relPath || '' });
    }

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
    sendOutbox(peerId, fileId) {
        return this.request('send_outbox', { peerId: peerId || '', fileId: fileId });
    }
    sendInbox(peerId, fileId) {
        return this.request('send_inbox', { peerId: peerId || '', fileId: fileId });
    }
    sendUsb(peerId, drive, relPath) {
        return this.request('send_usb', { peerId: peerId || '', drive: drive, relPath: relPath });
    }

    setSettings(patch) { return this.request('set_settings', patch || {}); }
    newRandomName() { return this.request('new_random_name'); }
    forgetTrusted(fingerprint) { return this.request('forget_trusted', { fingerprint: fingerprint }); }
}

/**
 * One-shot helper for optional-dependency apps: opens a transient connection,
 * runs a single request, and closes immediately so mgu-localsend can idle-exit.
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
 * Checks whether the optional mgu-localsend service is installed and responsive.
 * Never throws; resolves to boolean.
 */
function isAvailable(opts) {
    opts = opts || {};
    var sockPath = opts.socketPath || DEFAULT_SOCK;
    if (!opts.connectFn) {
        try {
            if (!fs.existsSync(sockPath)) {
                return Promise.resolve(false);
            }
        } catch (e) {
            return Promise.resolve(false);
        }
    }
    return oneShot('ping', {}, Object.assign({}, opts, { timeoutMs: opts.timeoutMs || 1500 }))
        .then(function (resp) { return !!(resp && resp.ok); })
        .catch(function () { return false; });
}

function enqueueOutbox(filePath, meta, opts) {
    meta = meta || {};
    return oneShot('enqueue_outbox', {
        path: filePath,
        title: meta.title || '',
        mimeType: meta.mimeType || ''
    }, opts);
}

function listInbox(ext, opts) {
    return oneShot('list_inbox', ext ? { ext: ext } : {}, opts)
        .then(function (resp) { return (resp && resp.items) || []; });
}

function claimInboxFile(fileId, destRelPath, opts) {
    opts = opts || {};
    return oneShot('claim_inbox', {
        fileId: fileId,
        destRelPath: destRelPath,
        removeAfter: !!opts.removeAfter
    }, opts);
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
    oneShot: oneShot,
    isAvailable: isAvailable,
    enqueueOutbox: enqueueOutbox,
    listInbox: listInbox,
    claimInboxFile: claimInboxFile,
    quickSend: quickSend,
    quickSendMultiple: quickSendMultiple
};
