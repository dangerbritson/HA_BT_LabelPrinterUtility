# BT Label Printer

A Home Assistant app (add-on) that prints labels on a Bluetooth TSPL thermal printer. Tested on a KNAON Y41BT with a Raspberry Pi 5.

This is an English adaptation of [ha-jadens-label](https://github.com/Jannik44/ha-jadens-label) by Jannik44.

## Install
1. Home Assistant → Settings → Apps → App store → ⋮ → Repositories
2. Add `https://github.com/dangerbritson/HA_BT_LabelPrinterUtility`
3. Install **BT Label Printer**, then follow its Documentation tab

## Names changed in 1.5.1
Earlier versions still used the original JADENS add-on's names for entities, the printer ID and the network announcement. They were renamed because this app works with any Bluetooth TSPL label printer. See `bt_label_printer/CHANGELOG.md` for what to update.

## Security
There is no password on the web page or print ports. Use it on a trusted home network only and never forward its ports to the internet.

## License
[PolyForm Noncommercial 1.0.0](LICENSE). Keep the license and the copyright notice when sharing.
