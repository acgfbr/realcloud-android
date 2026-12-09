# scrcpy-server

[scrcpy](https://github.com/Genymobile/scrcpy) 5.0.1 server with one change (`realcloud.patch`): the video bitrate can be changed while the encoder is running.

- New control message `TYPE_SET_VIDEO_BIT_RATE = 200`: `[200][bps u32]`.
- `video/LiveBitRate.java` calls `MediaCodec.setParameters(PARAMETER_KEY_VIDEO_BITRATE)` on the running encoder; the next encoder (after a reset) starts with the last value.

Build with `./build.sh`. scrcpy is licensed under the Apache License 2.0 (© Genymobile and Romain Vimont).
