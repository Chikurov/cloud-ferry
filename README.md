<p align="center"><img src="store-icon.png" width="80" alt=""></p>
<h1 align="center">Cloud Ferry</h1>
<p align="center">Download files and folders from Yandex Disk to your Umbrel</p>
<p align="center"><strong>English</strong> · <a href="README.ru.md">Русский</a></p>

Pick individual files or the entire disk with exclusions. Connect multiple accounts and run parallel downloads.

![Cloud Ferry main screen in the dark theme](docs/readme/home-dark-en.png)

## Installation

- [Install from the Community App Store](INSTALL.md).
- [Build the current sources with Docker Compose](deploy/standalone/README.md).
- To explore the interface without installing, download [preview.html](preview.html) and open it in a browser. The demo uses sample data.

## First download

1. Click **Connect disk** and sign in with Yandex ID (QR) or an app password. QR sign-in works without Yandex 360; app-password sign-in requires Yandex 360.
2. Click **Download**, select files, and click **Next**.
3. On the **Save to Umbrel** screen, review the destination and click **Download**.

The interface is available in English and Russian; choose the language in Settings.

On a new download, files that already exist in the destination are skipped. A resume adds missing files; it never overwrites an existing file whose contents differ. Such a task is shown as **Completed with skips**, and you can retry it or choose another folder. For parallel downloads, choose separate destination folders that are not nested inside each other.

[User guide (Russian)](docs/USER-GUIDE.md) · [Development (Russian)](docs/DEVELOPMENT.md) · [Report an issue](https://github.com/Chikurov/cloud-ferry/issues) · [MIT](LICENSE)

---

The full documentation is currently available in Russian. This page is a short English overview.
