'use strict';
/**
 * lib/views/files.js - Received Files, File Details, and USB Drive Picker views.
 *
 * Strict Node 8.16.2 compatibility: no optional chaining, no ??, no object spread.
 */
var helpers = require('../ui_helpers');
var PAGE_SIZE = helpers.PAGE_SIZE;
var formatBytes = helpers.formatBytes;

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
                sourceType: 'received',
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
        if (this.sendSelection && (this.sendSelection.sourceType === 'received' || this.sendSelection.sourceLabel === 'Received Files')) {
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
            this.detailStatus = this.errText('usb_not_found');
            this.renderFileDetails();
            return Promise.resolve();
        }
        var drive = this.usbDrives[0].name;
        this._usbCopyBusy = true;
        this.detailStatus = this.t('files.copying', 'Copying to {0}... {1}%', drive, 0);
        this.renderFileDetails();
        var lastPct = -1;
        return this.files.copyReceivedToUsb(item.fileName, drive, {
            onProgress: function (pct) {
                if (pct !== lastPct && (pct === 100 || pct - lastPct >= 10 || lastPct < 0)) {
                    lastPct = pct;
                    self.detailStatus = self.t('files.copying', 'Copying to {0}... {1}%', drive, pct);
                    self.renderFileDetails();
                }
            }
        }).then(function (res) {
            self._usbCopyBusy = false;
            self.detailStatus = self.t('files.savedTo', 'Saved to {0}', res.displayPath);
            self.showStatusPopup(
                self.t('files.popup.copiedTitle', 'Copied to USB Drive'),
                self.t('files.popup.copiedBody', 'Saved {0} to {1}/LocalSend', res.fileName, drive)
            );
            self.renderFileDetails();
        }).catch(function (err) {
            self._usbCopyBusy = false;
            self.log.warn('copyReceivedToUsb failed: ' + (err && err.message || err));
            self.detailStatus = self.errText(err);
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
            sourceType: 'received',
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
            this.detailStatus = this.errText(err);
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
            sourceType: 'usb',
            sourceDrive: this.usbDrive,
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

        this._setText('RECEIVED_FILES_TITLE', this.inboxPickerMode
            ? this.t('files.title.select', 'Select Received File')
            : this.t('files.title.received', 'Received Files'));
        if (total === 0) {
            this._setText('INBOX_HDR', this.t('files.hdr.empty', 'No received files yet.'));
        } else if (this.inboxPickerMode) {
            this._setText('INBOX_HDR', total === 1
                ? this.t('files.hdr.pickOne', '1 file  -  Select a file to send')
                : this.t('files.hdr.pickMany', '{0} files  -  Select a file to send', total));
        } else {
            this._setText('INBOX_HDR', total === 1
                ? this.t('files.hdr.viewOne', '1 file  -  Select a file for details')
                : this.t('files.hdr.viewMany', '{0} files  -  Select a file for details', total));
        }

        for (var i = 0; i < PAGE_SIZE; i++) {
            var item = list[start + i];
            ui.visible('INBOX_SLOT_' + i, !!item);
            if (item) {
                var from = item.senderAlias
                    ? this.t('files.fromSender', 'From {0}', item.senderAlias)
                    : this.t('files.receivedFile', 'Received file');
                this._setCells('INBOX_SLOT_' + i, {
                    Text1stRow: item.fileName,
                    Text2ndRow: formatBytes(item.size) + '  -  ' + from
                });
            }
        }
        ui.visible('INBOX_PREV', this.inboxPage > 0);
        if (this.inboxPage > 0) this._setText('INBOX_PREV', this.t('btn.prevPage', 'Previous Page'));
        ui.visible('INBOX_NEXT', start + PAGE_SIZE < total);
        if (start + PAGE_SIZE < total) this._setText('INBOX_NEXT', this.t('btn.nextPage', 'Next Page'));
        ui.visible('BTN_CLEAR_INBOX', !this.inboxPickerMode && total > 0);
        if (!this.inboxPickerMode && total > 0) {
            this._setText('BTN_CLEAR_INBOX', this.isConfirmArmed('clear_inbox')
                ? this.t('files.btn.confirmClearAll', 'Confirm Clear All Received Files')
                : this.t('files.btn.clearAll', 'Clear All Received Files'));
        }
    },

    renderFileDetails: function () {
        var ui = this.ui;
        var item = this.selectedInboxItem;
        if (!item) return;

        this._setText('FILE_DETAILS_TITLE', this.t('files.details.title', 'File Details'));
        var from = item.senderAlias
            ? this.t('files.fromSender', 'From {0}', item.senderAlias)
            : this.t('files.details.fromWifi', 'Received over car Wi-Fi');
        this._setText('DET_NAME', item.fileName);
        this._setText('DET_META', this.t('files.details.meta', '{0}  -  {1}\nSaved in Received Files', formatBytes(item.size), from));

        ui.visible('DET_STATUS', !!this.detailStatus);
        if (this.detailStatus) this._setText('DET_STATUS', this.detailStatus);

        var drives = this.usbDrives || [];
        this._setCells('BTN_DET_USB', {
            Text1stRow: this.t('files.details.copyTitle', 'Copy to USB Drive'),
            Text2ndRow: drives.length > 0
                ? this.t('files.details.copySub', 'Save to {0}/LocalSend', drives[0].name)
                : this.t('files.details.copyNoUsb', 'Insert a USB drive first')
        });
        this._setCells('BTN_DET_SEND', {
            Text1stRow: this.t('files.details.sendTitle', 'Send to Device'),
            Text2ndRow: this.t('files.details.sendSub', 'Select this file and choose a nearby device')
        });
        var armed = this.isConfirmArmed('delete_file_' + item.fileName);
        this._setCells('BTN_DET_DELETE', {
            Text1stRow: armed
                ? this.t('files.details.deleteConfirm', 'Confirm Delete File')
                : this.t('files.details.deleteTitle', 'Delete File'),
            Text2ndRow: armed
                ? this.t('files.details.deleteConfirmSub', 'Press again to permanently remove')
                : this.t('files.details.deleteSub', 'Press twice to remove from car')
        });
    },

    renderUsbPicker: function () {
        var ui = this.ui;
        var start = this.usbPage * PAGE_SIZE;

        this._setText('PICK_USB_FILES_TITLE', this.t('usb.title', 'Select USB File'));

        if (!this.usbDrive) {
            var drives = this.usbDrives || [];
            this._setText('PUSB_HDR', drives.length > 0
                ? this.t('usb.hdr.choose', 'Choose a USB Drive')
                : this.t('usb.hdr.none', 'No USB drive detected. Insert a USB drive and reopen.'));
            ui.visible('PUSB_UP', false);
            for (var d = 0; d < PAGE_SIZE; d++) {
                var drv = drives[start + d];
                ui.visible('PUSB_SLOT_' + d, !!drv);
                if (drv) {
                    this._setCells('PUSB_SLOT_' + d, {
                        Text1stRow: drv.name,
                        Text2ndRow: this.t('usb.driveSub', 'Browse files on USB drive')
                    });
                }
            }
            ui.visible('PUSB_PREV', this.usbPage > 0);
            if (this.usbPage > 0) this._setText('PUSB_PREV', this.t('btn.prevPage', 'Previous Page'));
            ui.visible('PUSB_NEXT', start + PAGE_SIZE < drives.length);
            if (start + PAGE_SIZE < drives.length) this._setText('PUSB_NEXT', this.t('btn.nextPage', 'Next Page'));
            return;
        }

        var entries = this.usbEntries || [];
        var loc = this.usbRelPath ? (this.usbDrive + '/' + this.usbRelPath) : this.usbDrive;
        this._setText('PUSB_HDR', entries.length > 0 ? loc : this.t('usb.hdr.empty', '{0}  -  Empty folder', loc));
        var showUp = !!(this.usbRelPath || this.usbDrives.length > 1);
        ui.visible('PUSB_UP', showUp);
        if (showUp) this._setText('PUSB_UP', this.t('btn.usbUp', 'Up One Folder'));
        for (var i = 0; i < PAGE_SIZE; i++) {
            var ent = entries[start + i];
            ui.visible('PUSB_SLOT_' + i, !!ent);
            if (ent) {
                this._setCells('PUSB_SLOT_' + i, {
                    Text1stRow: ent.isDir ? this.t('usb.folderPrefix', '[Folder] {0}', ent.name) : ent.name,
                    Text2ndRow: ent.isDir ? this.t('usb.openFolder', 'Open folder') : formatBytes(ent.size)
                });
            }
        }
        ui.visible('PUSB_PREV', this.usbPage > 0);
        if (this.usbPage > 0) this._setText('PUSB_PREV', this.t('btn.prevPage', 'Previous Page'));
        ui.visible('PUSB_NEXT', start + PAGE_SIZE < entries.length);
        if (start + PAGE_SIZE < entries.length) this._setText('PUSB_NEXT', this.t('btn.nextPage', 'Next Page'));
    }
};
