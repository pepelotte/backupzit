#!/bin/bash
# Builds the itdocs restore stick: a small Ubuntu 24.04 live system (HWE
# kernel, UEFI with Secure Boot through Ubuntu's signed shim and GRUB) that
# starts the BackupZit agent in recovery mode, the stick's screen and tools
# (itdocs-tools, shown by a full-screen browser) and remote support
# (MeshCentral). The management agent writes the image to a USB stick and
# puts restore.json on its RCONFIG partition.
#
#   sudo ./build-image.sh <version> <backupzit-agent> <itdocs-tools> <output.img>   (linux/amd64)
#
# Runs on Ubuntu 24.04 with: debootstrap squashfs-tools dosfstools mtools fdisk
# Partitions of the image (GPT):
#   1 RESTORE  FAT32  EFI system partition: shim, GRUB, kernel, initrd, squashfs
#   2 RCONFIG  FAT32  16 MiB, restore.json (written by the management agent)
set -euo pipefail
VERSION=${1:?usage: build-image.sh <version> <agent binary> <tools binary> <output.img>}
AGENT=$(realpath "${2:?agent binary}")
TOOLS=$(realpath "${3:?itdocs-tools binary}")
OUT=$(realpath -m "${4:?output image}")
SRC=$(cd "$(dirname "$0")" && pwd)
WORK=${WORK:-/var/tmp/itdocs-stick}
SUITE=noble
MIRROR=${MIRROR:-http://archive.ubuntu.com/ubuntu}

rm -rf "$WORK" && mkdir -p "$WORK"
ROOT=$WORK/root
debootstrap --variant=minbase --components=main,restricted,universe,multiverse "$SUITE" "$ROOT" "$MIRROR"
cat > "$ROOT/etc/apt/sources.list" <<SRC
deb $MIRROR $SUITE main restricted universe multiverse
deb $MIRROR $SUITE-updates main restricted universe multiverse
deb http://security.ubuntu.com/ubuntu $SUITE-security main restricted universe multiverse
SRC
mount --bind /dev "$ROOT/dev"; mount -t proc proc "$ROOT/proc"; mount -t sysfs sys "$ROOT/sys"
trap 'umount -l "$ROOT/dev" "$ROOT/proc" "$ROOT/sys" 2>/dev/null || true' EXIT
chroot "$ROOT" /bin/bash -euo pipefail <<'CHROOT'
export DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8
apt-get -o DPkg::Lock::Timeout=900 update
apt-get -o DPkg::Lock::Timeout=900 install -y --no-install-recommends \
    linux-generic-hwe-24.04 casper initramfs-tools systemd-sysv udev kmod \
    linux-firmware wireless-regdb iw wpasupplicant network-manager \
    ntfs-3g libhivex-bin libwin-hivex-perl fdisk gdisk util-linux dosfstools parted \
    ca-certificates iproute2 iputils-ping pciutils usbutils jq kbd console-setup locales less curl \
    xserver-xorg-core xserver-xorg-video-all xserver-xorg-input-libinput xinit x11-xserver-utils \
    python3-gi gir1.2-gtk-3.0 gir1.2-webkit2-4.1 fonts-dejavu-core \
    libxtst6 libxext6 libxfixes3 libxrandr2 libxdamage1 \
    smartmontools nvme-cli hdparm chntpw dislocker exfatprogs efibootmgr gddrescue testdisk sleuthkit partclone dmsetup dosfstools \
    stress-ng stressapptest glmark2-x11 mesa-utils libgl1-mesa-dri ethtool dmidecode xvfb xauth memtest86+
locale-gen de_DE.UTF-8
echo 'LANG=de_DE.UTF-8' > /etc/default/locale
printf 'XKBLAYOUT="de"\nXKBMODEL="pc105"\n' > /etc/default/keyboard
echo restore-stick > /etc/hostname
# NetworkManager manages every interface, including USB adapters plugged in later.
printf '[keyfile]\nunmanaged-devices=none\n' > /etc/NetworkManager/conf.d/10-all.conf
systemctl enable NetworkManager
systemctl mask apt-daily.timer apt-daily-upgrade.timer motd-news.timer 2>/dev/null || true
mkdir -p /var/tmp/efi && cd /var/tmp/efi && apt-get -o DPkg::Lock::Timeout=900 download shim-signed grub-efi-amd64-signed >/dev/null
apt-get clean
rm -rf /var/lib/apt/lists/* /var/cache/apt/*
CHROOT

install -m 0755 "$AGENT" "$ROOT/usr/local/bin/backupzit-agent"
install -m 0755 "$TOOLS" "$ROOT/usr/local/bin/itdocs-tools"
# RecuperaBit (GPLv3, pure Python) rebuilds NTFS folders for the deep
# search. Pinned version, checked against its known SHA-256.
RB_VERSION=1.1.6.post1
RB_SHA256=d60870471a43892c9e3dbf3e1d82e4736e1d546d41c3c675e8f2ca6b8ce86997
RB_TMP=$(mktemp -d)
python3 -m pip download --quiet --no-deps --only-binary=:all: -d "$RB_TMP" "recuperabit==$RB_VERSION"
RB_WHL=$(ls "$RB_TMP"/*.whl)
echo "$RB_SHA256  $RB_WHL" | sha256sum -c -
mkdir -p "$ROOT/usr/local/lib/itdocs/recuperabit"
python3 -m zipfile -e "$RB_WHL" "$ROOT/usr/local/lib/itdocs/recuperabit"
rm -rf "$RB_TMP"
for f in itdocs-stick-screen itdocs-rconfig itdocs-kiosk itdocs-gui itdocs-mesh itdocs-recuperabit itdocs-html2pdf; do
    install -m 0755 "$SRC/$f" "$ROOT/usr/local/bin/$f"
done
install -m 0644 "$SRC"/systemd/*.service "$ROOT/etc/systemd/system/"
# The public key of the backup server's signature for technician sticks
# (not secret). Without it every stick is a customer stick.
mkdir -p "$ROOT/etc/itdocs"
if [ -s "$SRC/stick-sign.pub" ]; then install -m 0644 "$SRC/stick-sign.pub" "$ROOT/etc/itdocs/stick-sign.pub"; fi
# The text screen (itdocs-stick-screen) only runs if the graphical one fails.
chroot "$ROOT" systemctl enable itdocs-rconfig.service backupzit-restore.service itdocs-tools.service itdocs-gui.service itdocs-mesh.service
chroot "$ROOT" systemctl mask getty@tty1.service
echo "$VERSION" > "$ROOT/etc/itdocs-restore-stick"

# Live medium: kernel, initrd and the compressed root.
MED=$WORK/medium && mkdir -p "$MED/casper" "$MED/EFI/BOOT" "$MED/EFI/ubuntu"
# The boot menu finds the stick by this file: the management agent renames
# the partition to the stick's label (RESTORE-<n>).
echo "$VERSION" > "$MED/.itdocs-restore-stick"
# casper's desktop steps do not apply to the stick (packages left out) and
# only print errors while starting.
for f in 22desktop_settings 30accessibility 31disable_update_notifier 33enable_apport_crashes 34disable_kde_services \
    37disable_screensaver_lubuntu 40install_driver_updates 41apt_cdrom 44pk_allow_ubuntu 45jackd2 52gnome_initial_setup \
    53disable_unattended_upgrades 57pollinate 59disable_mozc_autosetup 60_create_intaller_logdir 61desktop_canary_tweaks; do
    rm -f "$ROOT/usr/share/initramfs-tools/scripts/casper-bottom/$f"
done
KVER=$(find "$ROOT/lib/modules" -mindepth 1 -maxdepth 1 -printf "%f\n" | sort -V | tail -1)
chroot "$ROOT" update-initramfs -c -k "$KVER" >/dev/null 2>&1 || chroot "$ROOT" update-initramfs -u -k "$KVER"
cp "$ROOT/boot/vmlinuz-$KVER" "$MED/casper/vmlinuz"
cp "$ROOT/boot/initrd.img-$KVER" "$MED/casper/initrd"
umount -l "$ROOT/dev" "$ROOT/proc" "$ROOT/sys"; trap - EXIT
mksquashfs "$ROOT" "$MED/casper/filesystem.squashfs" -comp zstd -Xcompression-level 15 -e boot var/tmp/efi -noappend -quiet
# Signed boot chain from Ubuntu (Secure Boot).
# Taken from the stick's release (noble, plain amd64), not from the build host.
for d in "$ROOT"/var/tmp/efi/*.deb; do dpkg-deb -x "$d" "$WORK/efi"; done
rm -rf "$ROOT/var/tmp/efi"
cp "$WORK/efi/usr/lib/shim/shimx64.efi.signed.latest" "$MED/EFI/BOOT/BOOTX64.EFI" 2>/dev/null || \
    cp "$WORK/efi/usr/lib/shim/shimx64.efi.signed" "$MED/EFI/BOOT/BOOTX64.EFI"
cp "$WORK/efi/usr/lib/shim/mmx64.efi" "$MED/EFI/BOOT/mmx64.efi"
cp "$WORK/efi/usr/lib/grub/x86_64-efi-signed/grubx64.efi.signed" "$MED/EFI/BOOT/grubx64.efi"
for d in "$MED/EFI/BOOT" "$MED/EFI/ubuntu"; do
    cat > "$d/grub.cfg" <<'GRUB'
# The stick's tools set itdocs_next=winsetup to start the Windows setup on
# the partition WINSETUP once; while the setup restarts the computer, the
# stick offers to go on from the disk.
search --no-floppy --set=root --file /.itdocs-restore-stick
set timeout=2
set default=itdocs
set envfile=/EFI/itdocs/grubenv
if [ -s $envfile ]; then
    load_env --file $envfile itdocs_next
fi
if [ "$itdocs_next" = "winsetup" ]; then
    set itdocs_next=continue
    save_env --file $envfile itdocs_next
    set default=winsetup
    set timeout=0
elif [ "$itdocs_next" = "continue" ]; then
    set default=disk
    set timeout=5
elif [ "$itdocs_next" = "memtest" ]; then
    set itdocs_next=
    save_env --file $envfile itdocs_next
    set default=memtest
    set timeout=0
fi
menuentry "Windows-Installation fortsetzen (von der Platte starten)" --id disk {
    exit
}
menuentry "IT DOCS Restore-Stick" --id itdocs {
    search --no-floppy --set=root --file /.itdocs-restore-stick
    if [ -n "$itdocs_next" ]; then
        set itdocs_next=
        save_env --file $envfile itdocs_next
    fi
    linux /casper/vmlinuz boot=casper nopersistent quiet loglevel=3 splash noprompt fsck.mode=skip ---
    initrd /casper/initrd
}
menuentry "Arbeitsspeicher-Test (Memtest86+)" --id memtest {
    search --no-floppy --set=root --file /.itdocs-restore-stick
    if linux /EFI/itdocs/memtest86+x64.efi; then
        boot
    fi
    echo ""
    echo "Memtest86+ startet nur bei ausgeschaltetem Secure Boot."
    echo "Secure Boot im BIOS ausschalten, testen, danach wieder einschalten."
    echo "Zurueck zum Menue in 20 Sekunden (oder Taste druecken) ..."
    sleep --interruptible 20
}
menuentry "Windows-Setup vom Stick" --id winsetup {
    search --no-floppy --set=root --label WINSETUP
    chainloader /efi/boot/bootx64.efi
}
GRUB
done
# GRUB's environment block (1 KiB), written by the tools before a restart
# into the Windows setup.
mkdir -p "$MED/EFI/itdocs"
# Memtest86+ for the boot menu (needs Secure Boot off: it is not signed).
cp "$ROOT/boot/memtest86+x64.efi" "$MED/EFI/itdocs/memtest86+x64.efi"
{ printf '# GRUB Environment Block\n'; head -c $(( 1024 - 25 )) /dev/zero | tr '\0' '#'; } > "$MED/EFI/itdocs/grubenv"

# The image: room for the medium plus 10 %, then RCONFIG.
SIZE_MB=$(( $(du -sm "$MED" | cut -f1) * 11 / 10 + 64 ))
rm -f "$OUT"
truncate -s $(( (SIZE_MB + 16 + 2) * 1024 * 1024 )) "$OUT"
sfdisk -q "$OUT" <<PART
label: gpt
start=2048, size=$(( SIZE_MB * 2048 )), type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name="RESTORE"
size=$(( 16 * 2048 )), type=EBD0A0A2-B9E5-4433-87C0-68B6B72699C7, name="RCONFIG"
PART
P1=$(( 2048 * 512 )); P2=$(( (2048 + SIZE_MB * 2048) * 512 ))
mkfs.vfat -F 32 -n RESTORE --offset 2048 "$OUT" $(( SIZE_MB * 1024 )) >/dev/null
mkfs.vfat -F 16 -n RCONFIG --offset $(( 2048 + SIZE_MB * 2048 )) "$OUT" $(( 16 * 1024 )) >/dev/null
export MTOOLS_SKIP_CHECK=1
# nopersistent: casper must not add a partition "writable" on the stick (it
# does on sticks with free space, which would take the place of WINSETUP).
# The glob skips dot files: the marker is copied by name. The management
# agent and the boot menu both look for it.
mcopy -s -i "$OUT@@$P1" "$MED"/* "$MED/.itdocs-restore-stick" ::/
mdir -a -i "$OUT@@$P1" ::/.itdocs-restore-stick >/dev/null || { echo "marker file missing on RESTORE" >&2; exit 1; }
echo "Diese Partition beschreibt der Management-Agent (restore.json)." > "$WORK/LIESMICH.txt"
mcopy -i "$OUT@@$P2" "$WORK/LIESMICH.txt" ::/
rm -rf "$WORK"
ls -l "$OUT"
