# BT Label Printer

## Set up
1. Configuration tab: enter the printer's Bluetooth MAC address (or leave empty to search by name).
2. Save, start the app, and open its web page.
3. Choose the loaded **label size**, tap **Calibrate**, then **Test label**.

Only one app or phone can be connected to the printer at a time.

## Sizes
1.5×0.5, 2×1, 2.25×1.25, 2×2, 3×2 and 4×6 inches, or Custom (set in Configuration).

## Printing from other services
`POST http://<home-assistant>:8099/api/print`

- Text: form field `text` (`# heading`, `QR: ...`, `BC: ...`, `---`)
- File: form field `file` (PDF or image), or `url`
- Optional: `copies`

Printers that support IPP/AirPrint can also use `ipp://<home-assistant>:631/ipp/print`.

## Kept
1. Configuration: set **Kept webhook secret**, save, restart.
2. In Kept, an instance admin turns on **Admin → Settings → Allow private addresses**.
3. **Location settings → Label webhook**: address `http://<home-assistant-ip>:8099/api/kept`, header name empty, same secret.
4. Tap **Test webhook**. It prints a sample label.

Add a logo on the app's web page. It is stored on the device only.

## Troubleshooting
- Black, striped labels: set `compression` to `none`.
- Printing drifts between labels: tap **Calibrate**.
