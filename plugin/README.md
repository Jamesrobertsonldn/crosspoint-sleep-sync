Sleep Sync
==========

Each time the reader goes to sleep, this plugin asks your queue server for
the next waiting EPUB and saves it under /Books/Sync/ on the SD card. The
Library picks it up the next time it opens. Nothing runs on a clock: the
fetch happens only at sleep entry (and whenever the device is already
online and drains its queue).

Setup
-----

1. Create the folder /Books/Sync/ on the SD card (File Transfer web page,
   or USB Drive mode on a computer). The plugin cannot create it.

2. Copy config.example.json to config.json in this folder and edit it:

     server   verified private HTTPS queue route, e.g. https://reader.example.invalid/sleep-sync
     token    the shared token the server was started with

   Keep it as plain JSON with exactly those two keys. 2 KB maximum.
   Verify the reader can reach that private HTTPS route and validate its
   certificate before entering the token. Never share or log the token.

3. Settings > Connectivity > Plugins must be Enabled. Home > Plugins lists
   "Sleep Sync" and the events it receives (sleep.enter).

Limits
------

  * One file per sleep, oldest first.
  * Files over 1,000,000 bytes are never sent to the reader; the server
    keeps them aside for Calibre Wireless.
  * The fetch needs battery at 20% or more and a saved network in range.
  * An empty queue costs one short request and nothing else.

Server and enqueue tool: see the repository README.
