Fixed

- **Many small files saved at once by one organisation no longer wait for each other.** Finishing uploads take
  turns for a few places. A free place was kept for the upload that had waited longest, which asked for it only
  every half second, so about 4 files a second got through and some were answered "Server busy completing
  uploads". Now every upload whose turn it is takes a free place at once. The order between organisations and the
  number of places are unchanged.
