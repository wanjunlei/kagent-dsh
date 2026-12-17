#!/usr/bin/python3
"""Bounded local document/OCR/speech conversion, joined by DSH subprocess runtime.

Input is original bytes on stdin. Output is UTF-8 JSON; no model endpoint,
Actor history, shell interpolation, macros, or runtime package installation.
"""
import argparse
import ctypes
import ctypes.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

MAX_INPUT = 8 * 1024 * 1024
MAX_TEXT = 256 * 1024
DEADLINE = time.monotonic() + 55


def run(argv):
    remaining = DEADLINE - time.monotonic()
    if remaining <= 0:
        raise ValueError("converter deadline exceeded")
    result = subprocess.run(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, timeout=remaining, check=False)
    if result.returncode:
        raise ValueError("local conversion command failed: " + Path(argv[0]).name)
    if len(result.stdout) > MAX_TEXT:
        raise ValueError("converted text exceeds 256 KiB")
    return result.stdout.decode("utf-8", "strict")


def ocr(path, folder, language):
    if path.suffix == ".pdf":
        run(["/usr/bin/pdftoppm", "-f", "1", "-l", "8", "-scale-to", "2048",
             "-png", str(path), str(folder / "page")])
        images = sorted(folder.glob("page-*.png"))
    else:
        images = [path]
    parts = []
    for index, image in enumerate(images):
        if image.stat().st_size > 16 * 1024 * 1024:
            raise ValueError("rendered image exceeds 16 MiB")
        parts.append({"page": index + 1, "text": run([
            "/usr/bin/tesseract", str(image), "stdout", "-l", language, "--psm", "6"])})
    return {"scope": "local-ocr", "parts": parts, "language": language,
            "pageLimit": 8, "limitations": "Text recognition; no layout or semantic image interpretation."}


def office(path, folder):
    if path.read_bytes()[:8] != bytes.fromhex("d0cf11e0a1b11ae1"):
        raise ValueError("legacy Office input must have an OLE compound-file signature")
    output = folder / "output"
    output.mkdir()
    profile = folder / "office-profile"
    profile.mkdir()
    (profile / "user").mkdir()
    # A fresh, local profile never trusts document macros or external updates.
    (profile / "user/registrymodifications.xcu").write_text(
        '<?xml version="1.0"?><oor:items xmlns:oor="http://openoffice.org/2001/registry">'
        '<item oor:path="/org.openoffice.Office.Common/Security/Scripting">'
        '<prop oor:name="MacroSecurityLevel" oor:op="fuse"><value>3</value></prop>'
        '</item></oor:items>', encoding="utf-8")
    run(["/usr/bin/libreoffice", "-env:UserInstallation=" + profile.as_uri(), "--headless",
         "--nologo", "--nodefault", "--nofirststartwizard", "--convert-to", "pdf",
         "--outdir", str(output), str(path)])
    pdf = output / (path.stem + ".pdf")
    if not pdf.is_file() or pdf.stat().st_size > 32 * 1024 * 1024:
        raise ValueError("Office conversion did not produce a bounded PDF")
    text = run(["/usr/bin/pdftotext", "-layout", str(pdf), "-"])
    return {"scope": "legacy-office-text", "format": path.suffix[1:], "text": text,
            "limitations": "Macro execution disabled; rendered text is not an editable Office round trip."}


def decode_speech(path, folder):
    raw = folder / "speech.raw"
    run(["/usr/bin/ffmpeg", "-nostdin", "-v", "error", "-y", "-i", str(path), "-t", "60",
         "-vn", "-ar", "16000", "-ac", "1", "-f", "s16le", str(raw)])
    pcm = raw.read_bytes()
    if len(pcm) > 16000 * 2 * 60 or len(pcm) % 2:
        raise ValueError("speech samples exceed their bound")
    # These are offline recognizer assets, not additional LLM/provider adapters.
    model = Path("/usr/share/pocketsphinx/model/en-us")
    hmm = os.environ.get("DSH_ASR_HMM", str(model / "en-us"))
    lm = os.environ.get("DSH_ASR_LM", str(model / "en-us.lm.bin"))
    dictionary = os.environ.get("DSH_ASR_DICTIONARY", str(model / "cmudict-en-us.dict"))
    for name in (hmm, lm, dictionary):
        if not Path(name).is_absolute() or not Path(name).exists():
            raise ValueError("offline ASR asset is unavailable")
    lib = ctypes.CDLL(ctypes.util.find_library("pocketsphinx") or "libpocketsphinx.so.3")
    base = ctypes.CDLL(ctypes.util.find_library("sphinxbase") or "libsphinxbase.so.3")
    lib.ps_args.restype = ctypes.c_void_p
    base.cmd_ln_init.restype = ctypes.c_void_p
    base.cmd_ln_init.argtypes = [ctypes.c_void_p, ctypes.c_void_p, ctypes.c_int]
    config = base.cmd_ln_init(None, lib.ps_args(), 1,
                              ctypes.c_char_p(b"-hmm"), ctypes.c_char_p(os.fsencode(hmm)),
                              ctypes.c_char_p(b"-lm"), ctypes.c_char_p(os.fsencode(lm)),
                              ctypes.c_char_p(b"-dict"), ctypes.c_char_p(os.fsencode(dictionary)),
                              ctypes.c_char_p(b"-logfn"), ctypes.c_char_p(b"/dev/null"), None)
    if not config:
        raise ValueError("offline ASR configuration failed")
    lib.ps_init.argtypes = [ctypes.c_void_p]
    lib.ps_init.restype = ctypes.c_void_p
    decoder = lib.ps_init(config)
    try:
        if not decoder:
            raise ValueError("offline ASR initialization failed")
        lib.ps_start_utt.argtypes = [ctypes.c_void_p, ctypes.c_char_p]
        lib.ps_process_raw.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_int16), ctypes.c_size_t, ctypes.c_int, ctypes.c_int]
        lib.ps_end_utt.argtypes = [ctypes.c_void_p]
        lib.ps_get_hyp.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_int32), ctypes.POINTER(ctypes.c_char_p)]
        lib.ps_get_hyp.restype = ctypes.c_char_p
        samples = (ctypes.c_int16 * (len(pcm) // 2)).from_buffer_copy(pcm)
        if lib.ps_start_utt(decoder, None) < 0 or lib.ps_process_raw(decoder, samples, len(samples), 0, 1) < 0 or lib.ps_end_utt(decoder) < 0:
            raise ValueError("offline ASR decoding failed")
        hypothesis = lib.ps_get_hyp(decoder, None, None)
        return {"scope": "offline-speech-recognition", "text": hypothesis.decode("utf-8") if hypothesis else "",
                "recognizer": "pocketsphinx", "language": "configured-acoustic-model", "durationLimitSeconds": 60}
    finally:
        if decoder:
            lib.ps_free.argtypes = [ctypes.c_void_p]
            lib.ps_free(decoder)
        base.cmd_ln_free_r.argtypes = [ctypes.c_void_p]
        base.cmd_ln_free_r(config)


def video(path, folder, language):
    metadata = json.loads(run(["/usr/bin/ffprobe", "-v", "error", "-show_streams", "-of", "json", str(path)]))
    run(["/usr/bin/ffmpeg", "-nostdin", "-v", "error", "-y", "-i", str(path), "-t", "60",
         "-vf", "select=isnan(prev_selected_t)+gte(t-prev_selected_t\\,15),scale=1280:1280:force_original_aspect_ratio=decrease", "-vsync", "vfr", "-frames:v", "4", str(folder / "frame-%02d.png")])
    frames = []
    for index, frame in enumerate(sorted(folder.glob("frame-*.png"))):
        frames.append({"approxAtSeconds": index * 15, "text": ocr(frame, folder, language)["parts"][0]["text"]})
    audio = decode_speech(path, folder) if any(stream.get("codec_type") == "audio" for stream in metadata["streams"]) else None
    return {"scope": "offline-video-content", "visualScope": "sampled-frame-ocr", "frames": frames, "speech": audio,
            "durationLimitSeconds": 60, "frameLimit": 4,
            "limitations": "Frame text and recognized speech only; configure a video converter for general scene interpretation."}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--kind", choices=["ocr", "office", "audio", "video"], required=True)
    parser.add_argument("--format", default="bin", choices=["bin", "pdf", "png", "jpg", "jpeg", "gif", "webp", "doc", "xls", "ppt"])
    parser.add_argument("--language", default="eng+chi_sim")
    args = parser.parse_args()
    if not re.fullmatch(r"[a-z_]+(?:\+[a-z_]+)*", args.language):
        raise ValueError("invalid OCR language selection")
    data = sys.stdin.buffer.read(MAX_INPUT + 1)
    if not data or len(data) > MAX_INPUT:
        raise ValueError("converter input must contain 1 byte through 8 MiB")
    with tempfile.TemporaryDirectory(prefix="dsh-convert-") as name:
        folder = Path(name)
        path = folder / ("input." + args.format)
        path.write_bytes(data)
        if args.kind == "ocr":
            result = ocr(path, folder, args.language)
        elif args.kind == "office":
            result = office(path, folder)
        elif args.kind == "audio":
            result = decode_speech(path, folder)
        else:
            result = video(path, folder, args.language)
        output = json.dumps(result, ensure_ascii=False).encode("utf-8")
        if len(output) > MAX_TEXT:
            raise ValueError("converted text exceeds 256 KiB")
        sys.stdout.buffer.write(output + b"\n")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        # No source bytes, provider credentials or document paths in diagnostics.
        sys.stderr.write("Local conversion failed: " + type(exc).__name__ + "\n")
        sys.exit(1)
