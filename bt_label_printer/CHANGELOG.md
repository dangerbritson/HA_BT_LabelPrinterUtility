# Changelog

## 1.5.2
- Printers that never confirm jobs (KNAON Y41BT) no longer get each job sent twice or show as unreachable

## 1.5.1
Renamed everything that still carried the original JADENS add-on's name, because this app is meant for any Bluetooth TSPL label printer, not only JADENS. Credit to Jannik44's ha-jadens-label stays in the README and in this file.

- The printer now announces itself on the network as "BT Label Printer" (IPP/mDNS make and model), and Home Assistant shows the manufacturer as "Generic"
- Home Assistant entities were renamed from `jadens_label_*` to `bt_label_printer_*` (for example `sensor.jadens_label_status` is now `sensor.bt_label_printer_status`). Update any dashboards or automations that use the old names. The old MQTT device can be deleted under Settings, Devices & services, MQTT
- The printer's IPP ID (UUID) changed, so computers and phones that added it by IPP will see a new printer and the old one can be removed
- The add-on folder is now `bt_label_printer`. The Home Assistant slug (`ha_bt_label_printer`) is unchanged
- Internal names changed too: program name, Go module name, MQTT client ID, and `JADENS_SUPERVISOR_URL` is now `BT_LABEL_SUPERVISOR_URL`
- Kept on purpose: Bluetooth detection of printers named JADENS or JD-..., and the credits to the original author

## 1.5.0
- Kept label webhook (`/api/kept`), signed with a shared secret
- Bin label layout with optional ringed logo
- Cascadia Mono font (SIL Open Font License)

## 1.4.0
Adapted from ha-jadens-label 1.3.3 by Jannik44.

- English web page, settings, status messages and instructions
- Label size picker on the web page
- Recognizes KNAON / Y41 printer names (untested by name)
- Defaults: compression off, raw port 9100 off, 2×2 labels, speed 2
