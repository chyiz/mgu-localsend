'use strict';
/**
 * lib/views/files.js - Received Files, File Details, and USB Drive Picker views.
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var helpers = require('../ui_helpers');
var PAGE_SIZE = helpers.PAGE_SIZE;
var formatBytes = helpers.formatBytes;
var friendlyError = helpers.friendlyError;

module.exports = {
    openReceivedFiles: function (pickerMode) {
        this.inboxPickerMode = !!pickerMode;
        this.inboxPage = 0;
        this.confirmKey = null;
        this.refreshLocalStorage();
        this.refreshUsbDrives();
        this.renderReceivedFiles();
        return this.ui.open('RECEIVED_FILES');
    },

    onInboxSlotClick: function (idx) {
        var item = this.inboxItems[this.inboxPage * PAGE_SIZE + idx];
        if (!item) return Promise.resolve();

        if (this.inboxPickerMode) {
            this.sendSelection = {
                path: item.path,
                name: item.fileName,
                size: item.size,
                sourceLabel: 'Received Files'
            };
            this.inboxPickerMode = false;
            this.setSendNotice('');
            this.ui.close('RECEIVED_FILES');
            this.switchTab('send');
            return Promise.resolve();
        }

        this.selectedInboxItem = item;
        this.detailStatus = '';
        this.confirmKey = null;
        this.refreshUsbDrives();
        this.renderFileDetails();
        return this.ui.open('FILE_DETAILS');
    },

    onClearInbox: function () {
        if (!this.inboxItems.length) return Promise.resolve();
        if (!this.armConfirm('clear_inbox')) return Promise.resolve();
        this.files.clearReceived();
        this.refreshLocalStorage();
        this.inboxPage = 0;
        if (this.sendSelection && this.sendSelection.sourceLabel === 'Received Files') {
            this.sendSelection = null;
        }
        this.renderReceivedFiles();
        this.renderMain();
        return Promise.resolve();
    },

    onCopyDetailToUSB: function () {
        var self = this;
        var item = this.selectedInboxItem;
        if (!item || this._usbCopyBusy) return Promise.resolve();
        this.refreshUsbDrives();
        if (!this.usbDrives.length) {
            this.detailStatus = 'Insert a USB drive first to copy this file.';
            this.renderFileDetails();
            return Promise.resolve();
        }
        var drive = this.usbDrives[0].name;
        this._usbCopyBusy = true;
        this.detailStatus = 'Copying to ' + drive + '... 0%';
        this.renderFileDetails();
        var lastPct = -1;
        return this.files.copyReceivedToUsb(item.fileName, drive, {
            onProgress: function (pct) {
                if (pct !== lastPct && (pct === 100 || pct - lastPct >= 10 || lastPct < 0)) {
                    lastPct = pct;
                    self.detailStatus = 'Copying to ' + drive + '... ' + pct + '%';
                    self.renderFileDetails();
                }
            }
        }).then(function (res) {
            self._usbCopyBusy = false;
            self.detailStatus = 'Saved to ' + res.displayPath;
            self.showStatusPopup('Copied to USB Drive', 'Saved ' + res.fileName + ' to ' + drive + '/LocalSend');
            self.renderFileDetails();
        }).catch(function (err) {
            self._usbCopyBusy = false;
            self.log.warn('copyReceivedToUsb failed: ' + (err && err.message || err));
            self.detailStatus = friendlyError(err);
            self.renderFileDetails();
        });
    },

    onSendDetailFile: function () {
        var item = this.selectedInboxItem;
        if (!item) return Promise.resolve();
        this.sendSelection = {
            path: item.path,
            name: item.fileName,
            size: item.size,
            sourceLabel: 'Received Files'
        };
        this.setSendNotice('');
        this.ui.close('FILE_DETAILS');
        this.ui.close('RECEIVED_FILES');
        this.switchTab('send');
        return Promise.resolve();
    },

    onDeleteDetailFile: function () {
        var item = this.selectedInboxItem;
        if (!item) return Promise.resolve();
        if (!this.armConfirm('delete_file_' + item.fileName)) return Promise.resolve();
        try {
            this.files.deleteReceived(item.fileName);
            this.selectedInboxItem = null;
            if (this.sendSelection && this.sendSelection.path === item.path) {
                this.sendSelection = null;
            }
            this.refreshLocalStorage();
            this.ui.close('FILE_DETAILS');
            this.renderReceivedFiles();
            this.renderMain();
        } catch (err) {
            this.detailStatus = friendlyError(err);
            this.renderFileDetails();
        }
        return Promise.resolve();
    },

    openUsbPicker: function () {
        this.usbPage = 0;
        this.usbDrive = null;
        this.usbRelPath = '';
        this.usbEntries = [];
        this.refreshUsbDrives();
        if (this.usbDrives.length === 1) {
            this.browseUsbDir(this.usbDrives[0].name, '');
        } else {
            this.renderUsbPicker();
        }
        return this.ui.open('PICK_USB_FILES');
    },

    browseUsbDir: function (drive, relPath) {
        this.usbDrive = drive;
        this.usbRelPath = relPath || '';
        this.usbPage = 0;
        this.usbEntries = this.files.browseUsb(drive, this.usbRelPath);
        this.renderUsbPicker();
        return Promise.resolve();
    },

    onUsbUp: function () {
        if (!this.usbDrive) return Promise.resolve();
        if (!this.usbRelPath) {
            if (this.usbDrives.length > 1) {
                this.usbDrive = null;
                this.usbEntries = [];
                this.usbPage = 0;
                this.renderUsbPicker();
            }
            return Promise.resolve();
        }
        var parts = this.usbRelPath.split('/').filter(Boolean);
        parts.pop();
        return this.browseUsbDir(this.usbDrive, parts.join('/'));
    },

    onUsbSlotClick: function (idx) {
        if (!this.usbDrive) {
            var drive = this.usbDrives[this.usbPage * PAGE_SIZE + idx];
            if (!drive) return Promise.resolve();
            return this.browseUsbDir(drive.name, '');
        }
        var entry = this.usbEntries[this.usbPage * PAGE_SIZE + idx];
        if (!entry) return Promise.resolve();
        if (entry.isDir) {
            return this.browseUsbDir(this.usbDrive, entry.relPath);
        }
        this.sendSelection = {
            path: entry.fullPath,
            name: entry.name,
            size: entry.size,
            sourceLabel: 'USB (' + this.usbDrive + ')'
        };
        this.setSendNotice('');
        this.ui.close('PICK_USB_FILES');
        this.renderMain();
        return Promise.resolve();
    },

    renderReceivedFiles: function () {
        var ui = this.ui;
        var list = this.inboxItems || [];
        var total = list.length;
        var start = this.inboxPage * PAGE_SIZE;

        ui.text('RECEIVED_FILES_TITLE', this.inboxPickerMode ? 'Select Received File' : 'Received Files');
        if (total === 0) {
            ui.text('INBOX_HDR', 'No received files yet.');
        } else if (this.inboxPickerMode) {
            ui.text('INBOX_HDR', total + (total === 1 ? ' file' : ' files') + '  -  Select a file to send');
        } else {
            ui.text('INBOX_HDR', total + (total === 1 ? ' file' : ' files') + '  -  Select a file for details');
        }

        for (var i = 0; i < PAGE_SIZE; i++) {
            var item = list[start + i];
            ui.visible('INBOX_SLOT_' + i, !!item);
            if (item) {
                var from = item.senderAlias ? 'From ' + item.senderAlias : 'Received file';
                ui.cells('INBOX_SLOT_' + i, 0, {
                    Text1stRow: item.fileName,
                    Text2ndRow: formatBytes(item.size) + '  -  ' + from
                });
            }
        }
        ui.visible('INBOX_PREV', this.inboxPage > 0);
        ui.visible('INBOX_NEXT', start + PAGE_SIZE < total);
        ui.visible('BTN_CLEAR_INBOX', !this.inboxPickerMode && total > 0);
        if (!this.inboxPickerMode && total > 0) {
            ui.text('BTN_CLEAR_INBOX', this.isConfirmArmed('clear_inbox')
                ? 'Confirm Clear All Received Files'
                : 'Clear All Received Files');
        }
    },

    renderFileDetails: function () {
        var ui = this.ui;
        var item = this.selectedInboxItem;
        if (!item) return;

        var from = item.senderAlias ? 'From ' + item.senderAlias : 'Received over car Wi-Fi';
        ui.text('DET_NAME', item.fileName);
        ui.text('DET_META', formatBytes(item.size) + '  -  ' + from + '\nSaved in Received Files');

        ui.visible('DET_STATUS', !!this.detailStatus);
        if (this.detailStatus) ui.text('DET_STATUS', this.detailStatus);

        var drives = this.usbDrives || [];
        ui.cells('BTN_DET_USB', 0, {
            Text1stRow: 'Copy to USB Drive',
            Text2ndRow: drives.length > 0
                ? 'Save to ' + drives[0].name + '/LocalSend'
                : 'Insert a USB drive first'
        });
        ui.cells('BTN_DET_SEND', 0, {
            Text1stRow: 'Send to Device',
            Text2ndRow: 'Select this file and choose a nearby device'
        });
        var armed = this.isConfirmArmed('delete_file_' + item.fileName);
        ui.cells('BTN_DET_DELETE', 0, {
            Text1stRow: armed ? 'Confirm Delete File' : 'Delete File',
            Text2ndRow: armed ? 'Press again to permanently remove' : 'Press twice to remove from car'
        });
    },

    renderUsbPicker: function () {
        var ui = this.ui;
        var start = this.usbPage * PAGE_SIZE;

        if (!this.usbDrive) {
            var drives = this.usbDrives || [];
            ui.text('PUSB_HDR', drives.length > 0 ? 'Choose a USB Drive' : 'No USB drive detected. Insert a USB drive and reopen.');
            ui.visible('PUSB_UP', false);
            for (var d = 0; d < PAGE_SIZE; d++) {
                var drv = drives[start + d];
                ui.visible('PUSB_SLOT_' + d, !!drv);
                if (drv) {
                    ui.cells('PUSB_SLOT_' + d, 0, {
                        Text1stRow: drv.name,
                        Text2ndRow: 'Browse files on USB drive'
                    });
                }
            }
            ui.visible('PUSB_PREV', this.usbPage > 0);
            ui.visible('PUSB_NEXT', start + PAGE_SIZE < drives.length);
            return;
        }

        var entries = this.usbEntries || [];
        var loc = this.usbRelPath ? (this.usbDrive + '/' + this.usbRelPath) : this.usbDrive;
        ui.text('PUSB_HDR', entries.length > 0 ? loc : (loc + '  -  Empty folder'));
        ui.visible('PUSB_UP', !!(this.usbRelPath || this.usbDrives.length > 1));
        for (var i = 0; i < PAGE_SIZE; i++) {
            var ent = entries[start + i];
            ui.visible('PUSB_SLOT_' + i, !!ent);
            if (ent) {
                ui.cells('PUSB_SLOT_' + i, 0, {
                    Text1stRow: ent.isDir ? '[Folder] ' + ent.name : ent.name,
                    Text2ndRow: ent.isDir ? 'Open folder' : formatBytes(ent.size)
                });
            }
        }
        ui.visible('PUSB_PREV', this.usbPage > 0);
        ui.visible('PUSB_NEXT', start + PAGE_SIZE < entries.length);
    }
};
