# Restart points for compressed RAR videos

Status: approved and built

## Why

A compressed RAR member can only be decoded from its start. Opening one today
downloads and unpacks the whole file to `cache/unpacked`, where it stays for up to
an hour (`internal/nzbfilesystem`, `unpackedFile`). For a 4 GB movie that is about
1.5 minutes at 50 MiB/s and 4 GB of disk, again after each hour.

Goal: after one full pass, open and jump within such a video in a few seconds or
less, without keeping the unpacked file.

## What was measured

Prototype on a copy of rardecode, one generated 907 MB MP4, RAR5, simulated
15 MiB/s. Real videos may need more.

| Spacing | Saved, 32 MB / 128 MB dictionary | Median jump |
|---|---|---|
| 4 MiB | 0.51 % / 1.28 % | 0.25 s |
| 16 MiB | 0.37 % / 1.10 % | 0.94 s |
| 64 MiB | 0.12 % / 0.74 % | 2.8 s |

All jumps returned the right bytes. Decoding ran at about 100 MB/s. The prototype
ignored RAR filters, which the last 0.3 MB of the file needed.

The final code on a generated 216 MB file, without network delays:

| Spacing | Saved, 32 MB / 128 MB dictionary | Median decoding per jump | Median download per jump |
|---|---|---|---|
| 16 MiB | 0.18 % / 0.47 % | 0.07 s | 7 to 9 MiB |
| 64 MiB | 0.04 % / 0.28 % | 0.25 s | 29 to 37 MiB |

## Approaches

1. **Keep unpacked files longer.** Smallest change, but costs the full size per
   movie.
2. **Restart points with the whole dictionary.** Simple, but 32 to 128 MB each.
3. **Restart points with only the bytes that are used later.** Chosen: well below
   1.5 % in the test, at the price of our own decoder code.

## Design

**Restart point.** Taken at the first RAR5 block that starts at least the configured
distance after the previous point, and never inside a pending filter. It holds the
packed and unpacked position, the code length table, the last four offsets and the
last length, and those older bytes that are referred to before the next point. A
read that passes the next point loads that one's bytes as well.

**Decoder.** The RAR5 decoder of rardecode (BSD licence) is copied to
`internal/compressed/rar5` and extended to record and to start from points. Headers
are still read by rardecode. No fork of the library to maintain, and all other
formats keep using it. Filters must work, including after a jump.

**Creating the points.** Recorded during any full unpack, so opening a video for the
first time is enough. After an import, a background job does the same without writing
the video to disk: one at a time, with import priority, so that playback goes first.
Its queue is not kept over a restart; those videos get their points at the first open.
Points are only saved once the checksum of the whole file was right.

**Storage.** One deflated file per video in `cache/restart-points`, named after the
same content key that the unpack cache uses. It is a cache: if it is missing,
damaged or of an old version, the video is unpacked as today and the file is written
again. It is removed when no imported file uses it any more, which is checked every
six hours; files younger than a day are left alone. Files shorter than the distance
between two points get none, as they would be read from their start anyway.

**Reading.** With points, a file is served by a decoder that starts at the nearest
point before the read and goes on from there. A small jump forward continues with the
running decoder. Nothing is written to disk.

**Memory.** Each running decoder needs its dictionary in RAM (usually 32 MB, at most
128 MB). At most 8 run at once; idle ones are stopped after 30 seconds and start
again at their next read.

**Settings** (import section)

- Restart point distance in MiB: default 64, 4 to 1024, 0 turns the feature off.
  A change applies to points created afterwards.
- Create restart points after import: on by default. It downloads each compressed
  RAR5 video once in full.

**Limit.** If the points of a video would take more than 5 % of its size, they are
dropped and the video is served as today.

**Size limit.** The unpack limit for videos is now 5120 MB by default instead of 400,
and both limits can be set up to 64 GB instead of 4095 MB, for all archive formats.

## Not included

- RAR4, zip, solid and encrypted archives: they behave as today.

## Checks

- Every jump, sequential read and read across points equals the original, for
  generated RAR5 archives with 32 and 128 MB dictionaries, with and without filters,
  in one and in several volumes.
- A missing, cut off or altered points file falls back to a full unpack.
- Fuzzing of the points file and of the decoder, as the input is untrusted.
- Size and jump time are measured again with the real code.
