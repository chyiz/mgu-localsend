'use strict';
/**
 * local_files.js - Direct Node 8.16.2 filesystem helper for MGU LocalSend.
 *
 * Manages files received directly into MGU LocalSend's own OAP data directory
 * (<dataDir>/received/) and browses/copies files on mounted USB drives (/media/*)
 * without any central daemon spool or USB helper RPCs.
 *
 * Strict Node 8.16.2 (ES2017): no fs.mkdirSync(..., { recursive: true }),
 * no fs.readdirSync(..., { withFileTypes: true }), no optional chaining.
 */
var fs = require('fs');
var path = require('path');

function mkdirpSync(dir) {
    var target = path.resolve(dir);
    var missing = [];
    var cur = target;
    while (!fs.existsSync(cur)) {
        missing.push(cur);
        var parent = path.dirname(cur);
        if (parent === cur) break;
        cur = parent;
    }
    for (var i = missing.length - 1; i >= 0; i--) {
        try {
            fs.mkdirSync(missing[i], 488); // 0o750
        } catch (err) {
            if (!err || err.code !== 'EEXIST') throw err;
        }
    }
}

function isSafeSingleName(name) {
    if (!name || typeof name !== 'string') return false;
    if (name === '.' || name === '..' || name.charAt(0) === '.') return false;
    if (name.indexOf('/') >= 0 || name.indexOf('\\') >= 0 || name.indexOf('\0') >= 0) return false;
    return true;
}

function isWithinDir(candidate, rootDir) {
    var rel = path.relative(rootDir, candidate);
    if (!rel || rel === '.' || rel === '..') return false;
    if (rel.indexOf('..' + path.sep) === 0 || path.isAbsolute(rel)) return false;
    return true;
}

function uniqueDestPath(dir, fileName) {
    var candidate = path.join(dir, fileName);
    if (!fs.existsSync(candidate)) return candidate;
    var ext = path.extname(fileName);
    var base = ext ? fileName.slice(0, -ext.length) : fileName;
    for (var i = 1; i < 1000; i++) {
        var next = path.join(dir, base + ' (' + i + ')' + ext);
        if (!fs.existsSync(next)) return next;
    }
    return path.join(dir, base + '_' + Date.now() + ext);
}

function makeCodedError(code, message) {
    var err = new Error(message);
    err.code = code;
    return err;
}

function copyFileAtomicAsync(srcPath, dstPath, opts) {
    opts = opts || {};
    var partPath = dstPath + '.part.' + process.pid;
    var bufSize = 256 * 1024;
    return new Promise(function (resolve, reject) {
        var srcFd = -1;
        var dstFd = -1;
        var total = 0;
        var done = 0;
        var buf = Buffer.alloc(bufSize);
        var settled = false;

        function closeFd(fd, cb) {
            if (fd < 0) {
                cb();
                return;
            }
            fs.close(fd, function () { cb(); });
        }

        function fail(err) {
            if (settled) return;
            settled = true;
            var sfd = srcFd;
            var dfd = dstFd;
            srcFd = -1;
            dstFd = -1;
            closeFd(dfd, function () {
                closeFd(sfd, function () {
                    fs.unlink(partPath, function () {
                        reject(err);
                    });
                });
            });
        }

        function writeChunk(bytesRead, offset) {
            fs.write(dstFd, buf, offset, bytesRead - offset, null, function (wErr, written) {
                if (wErr) {
                    fail(wErr);
                    return;
                }
                var nextOffset = offset + written;
                if (nextOffset < bytesRead) {
                    writeChunk(bytesRead, nextOffset);
                    return;
                }
                done += bytesRead;
                if (typeof opts.onProgress === 'function' && total > 0) {
                    opts.onProgress(Math.min(99, Math.round((done * 100) / total)));
                }
                readNext();
            });
        }

        function readNext() {
            fs.read(srcFd, buf, 0, buf.length, null, function (rErr, bytesRead) {
                if (rErr) {
                    fail(rErr);
                    return;
                }
                if (!bytesRead) {
                    fs.fsync(dstFd, function (syncErr) {
                        if (syncErr) {
                            fail(syncErr);
                            return;
                        }
                        var sfd = srcFd;
                        var dfd = dstFd;
                        srcFd = -1;
                        dstFd = -1;
                        closeFd(dfd, function () {
                            closeFd(sfd, function () {
                                fs.rename(partPath, dstPath, function (renErr) {
                                    if (renErr) {
                                        fail(renErr);
                                        return;
                                    }
                                    if (settled) return;
                                    settled = true;
                                    if (typeof opts.onProgress === 'function') opts.onProgress(100);
                                    resolve();
                                });
                            });
                        });
                    });
                    return;
                }
                writeChunk(bytesRead, 0);
            });
        }

        fs.open(srcPath, 'r', function (openSrcErr, fd) {
            if (openSrcErr) {
                fail(openSrcErr);
                return;
            }
            srcFd = fd;
            fs.fstat(srcFd, function (statErr, st) {
                if (statErr) {
                    fail(statErr);
                    return;
                }
                total = st.size;
                fs.open(partPath, 'w', 420, function (openDstErr, wfd) { // 0o644 for FAT/exFAT USB compatibility
                    if (openDstErr) {
                        fail(openDstErr);
                        return;
                    }
                    dstFd = wfd;
                    readNext();
                });
            });
        });
    });
}

function LocalFileStore(opts) {
    opts = opts || {};
    this.dataDir = path.resolve(opts.dataDir || process.cwd());
    this.receivedDir = path.join(this.dataDir, 'received');
    this.metaPath = path.join(this.receivedDir, '.meta.json');
    this.usbRoot = path.resolve(opts.usbRoot || '/media');
}

LocalFileStore.prototype._readMeta = function () {
    try {
        if (!fs.existsSync(this.metaPath)) return {};
        var parsed = JSON.parse(fs.readFileSync(this.metaPath, 'utf8'));
        return (parsed && typeof parsed === 'object') ? parsed : {};
    } catch (e) {
        return {};
    }
};

LocalFileStore.prototype._writeMeta = function (meta) {
    try {
        mkdirpSync(this.receivedDir);
        var tmp = this.metaPath + '.' + process.pid + '.tmp';
        fs.writeFileSync(tmp, JSON.stringify(meta, null, 2) + '\n', 'utf8');
        fs.renameSync(tmp, this.metaPath);
    } catch (e) {}
};

LocalFileStore.prototype.recordDelivered = function (files) {
    if (!Array.isArray(files) || !files.length) return;
    var meta = this._readMeta();
    var changed = false;
    for (var i = 0; i < files.length; i++) {
        var f = files[i];
        var name = f && f.fileName ? path.basename(String(f.fileName)) : '';
        if (!isSafeSingleName(name)) continue;
        meta[name] = {
            senderAlias: (f && f.senderAlias) ? String(f.senderAlias) : '',
            createdAt: Number(f && f.createdAt) || Date.now()
        };
        changed = true;
    }
    if (changed) this._writeMeta(meta);
};

LocalFileStore.prototype.listReceived = function () {
    if (!fs.existsSync(this.receivedDir)) {
        return { items: [], totalBytes: 0 };
    }
    var meta = this._readMeta();
    var entries;
    try {
        entries = fs.readdirSync(this.receivedDir);
    } catch (e) {
        return { items: [], totalBytes: 0 };
    }
    var items = [];
    var totalBytes = 0;
    for (var i = 0; i < entries.length; i++) {
        var name = entries[i];
        if (!isSafeSingleName(name) || name.indexOf('.part.') >= 0) continue;
        var full = path.join(this.receivedDir, name);
        var st;
        try {
            st = fs.lstatSync(full);
        } catch (e) {
            continue;
        }
        if (!st.isFile() || st.isSymbolicLink()) continue;
        var m = meta[name] || {};
        var createdAt = Number(m.createdAt) || Math.floor(st.mtimeMs || 0);
        totalBytes += st.size;
        items.push({
            fileName: name,
            path: full,
            size: st.size,
            senderAlias: m.senderAlias || '',
            createdAt: createdAt
        });
    }
    items.sort(function (a, b) {
        if (b.createdAt !== a.createdAt) return b.createdAt - a.createdAt;
        return a.fileName < b.fileName ? -1 : (a.fileName > b.fileName ? 1 : 0);
    });
    return { items: items, totalBytes: totalBytes };
};

LocalFileStore.prototype.deleteReceived = function (fileName) {
    if (!isSafeSingleName(fileName)) {
        throw new Error('Invalid file name');
    }
    var full = path.join(this.receivedDir, fileName);
    if (!isWithinDir(full, this.receivedDir)) {
        throw new Error('Invalid file path');
    }
    try {
        fs.unlinkSync(full);
    } catch (err) {
        if (!err || err.code !== 'ENOENT') throw err;
    }
    var meta = this._readMeta();
    if (Object.prototype.hasOwnProperty.call(meta, fileName)) {
        delete meta[fileName];
        this._writeMeta(meta);
    }
};

LocalFileStore.prototype.clearReceived = function () {
    var snap = this.listReceived();
    for (var i = 0; i < snap.items.length; i++) {
        try { fs.unlinkSync(snap.items[i].path); } catch (e) {}
    }
    this._writeMeta({});
};

LocalFileStore.prototype.listUsbDrives = function () {
    if (!fs.existsSync(this.usbRoot)) return [];
    var names;
    try {
        names = fs.readdirSync(this.usbRoot);
    } catch (e) {
        return [];
    }
    var drives = [];
    for (var i = 0; i < names.length; i++) {
        var name = names[i];
        if (!isSafeSingleName(name)) continue;
        var full = path.join(this.usbRoot, name);
        try {
            var st = fs.statSync(full);
            if (st.isDirectory()) {
                drives.push({ name: name, path: full });
            }
        } catch (e) {}
    }
    drives.sort(function (a, b) {
        return a.name.toLowerCase() < b.name.toLowerCase() ? -1 : (a.name.toLowerCase() > b.name.toLowerCase() ? 1 : 0);
    });
    return drives;
};

LocalFileStore.prototype.browseUsb = function (driveName, relPath) {
    if (!isSafeSingleName(driveName)) return [];
    var driveRoot;
    try {
        driveRoot = fs.realpathSync(path.join(this.usbRoot, driveName));
    } catch (e) {
        return [];
    }
    var cleanRel = String(relPath || '').replace(/^\/+/, '');
    var targetDir = cleanRel ? path.resolve(driveRoot, cleanRel) : driveRoot;
    if (targetDir !== driveRoot && !isWithinDir(targetDir, driveRoot)) {
        return [];
    }
    var realTarget;
    try {
        realTarget = fs.realpathSync(targetDir);
    } catch (e) {
        return [];
    }
    if (realTarget !== driveRoot && !isWithinDir(realTarget, driveRoot)) {
        return [];
    }
    var names;
    try {
        names = fs.readdirSync(realTarget);
    } catch (e) {
        return [];
    }
    var out = [];
    for (var i = 0; i < names.length; i++) {
        var name = names[i];
        if (!name || name.charAt(0) === '.') continue;
        var entryFull = path.join(realTarget, name);
        var realEntry;
        var st;
        try {
            realEntry = fs.realpathSync(entryFull);
            if (!isWithinDir(realEntry, driveRoot)) continue;
            st = fs.statSync(realEntry);
        } catch (e) {
            continue;
        }
        var childRel = cleanRel ? (cleanRel + '/' + name) : name;
        if (st.isDirectory()) {
            out.push({ name: name, relPath: childRel, fullPath: realEntry, isDir: true, size: 0 });
        } else if (st.isFile()) {
            out.push({ name: name, relPath: childRel, fullPath: realEntry, isDir: false, size: st.size });
        }
    }
    out.sort(function (a, b) {
        if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
        var an = a.name.toLowerCase();
        var bn = b.name.toLowerCase();
        return an < bn ? -1 : (an > bn ? 1 : 0);
    });
    return out;
};

LocalFileStore.prototype.copyReceivedToUsb = function (fileName, driveName, opts) {
    if (!isSafeSingleName(fileName)) {
        return Promise.reject(makeCodedError('file_unreadable', 'File could not be read.'));
    }
    if (!isSafeSingleName(driveName)) {
        return Promise.reject(makeCodedError('usb_not_found', 'Insert a USB drive first to copy this file.'));
    }
    var srcPath = path.join(this.receivedDir, fileName);
    if (!fs.existsSync(srcPath)) {
        return Promise.reject(makeCodedError('file_not_found', 'This file is no longer available.'));
    }
    var driveRoot;
    try {
        driveRoot = fs.realpathSync(path.join(this.usbRoot, driveName));
    } catch (e) {
        return Promise.reject(makeCodedError('usb_not_found', 'Insert a USB drive first to copy this file.'));
    }
    var exportDir = path.join(driveRoot, 'LocalSend');
    var destPath;
    try {
        mkdirpSync(exportDir);
        destPath = uniqueDestPath(exportDir, fileName);
    } catch (err) {
        return Promise.reject(translateUsbError(err));
    }
    return copyFileAtomicAsync(srcPath, destPath, opts).then(function () {
        var finalName = path.basename(destPath);
        return {
            destPath: destPath,
            fileName: finalName,
            displayPath: driveName + '/LocalSend/' + finalName
        };
    }).catch(function (err) {
        throw translateUsbError(err);
    });
};

function translateUsbError(err) {
    var code = err && err.code;
    if (code === 'EROFS' || code === 'EACCES' || code === 'EPERM') {
        return makeCodedError('usb_read_only', 'The USB drive is read-only or write-protected.');
    }
    if (code === 'ENOSPC') {
        return makeCodedError('usb_no_space', 'Not enough free space on the USB drive.');
    }
    return makeCodedError('usb_copy_failed', 'Could not copy file to USB drive.');
}

module.exports = {
    LocalFileStore: LocalFileStore,
    mkdirpSync: mkdirpSync
};
