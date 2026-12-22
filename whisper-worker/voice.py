"""Validate and convert local voice notes, counting decoded samples."""
import math
import shutil
import sys

import av


def prepare_voice(path, output):
    rate = 24000
    samples = 0
    with av.open(path, options={"protocol_whitelist": "file"}) as source:
        stream = source.streams.audio[0]
        original = source.format.name == "ogg" and stream.codec_context.name in ("opus", "libopus")
        if original:
            for frame in source.decode(stream):
                rate = frame.sample_rate
                samples += frame.samples
            shutil.copyfile(path, output)
        else:
            with av.open(output, "w", format="ogg") as dest:
                audio = dest.add_stream("libopus", rate=rate)
                audio.layout = "mono"
                resampler = av.AudioResampler(format="s16", layout="mono", rate=rate)
                for frame in source.decode(stream):
                    for block in resampler.resample(frame):
                        block.pts = None
                        samples += block.samples
                        dest.mux(audio.encode(block))
                for block in resampler.resample(None):
                    block.pts = None
                    samples += block.samples
                    dest.mux(audio.encode(block))
                dest.mux(audio.encode())
    if not samples:
        raise ValueError("empty recording")
    return math.ceil(samples / rate)


if __name__ == "__main__":
    print(prepare_voice(*sys.argv[1:]))
