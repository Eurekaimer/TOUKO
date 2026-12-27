#!/usr/bin/env python3
"""Paired Linux process benchmarks; never open the user's TOUKO workspace."""

import argparse
import hashlib
import json
import math
import os
import runpy
import shutil
import signal
import statistics
import subprocess
import tempfile
import time
from pathlib import Path

from benchmark_core import SEED, child_environment, require
from benchmark_fixtures import make_png
from benchmark_server import http_read, read_server_startup, stop_server, validate_state
from benchmark_state import cli_call, cli_json, decode_json


def elapsed(start):
    return 1000 * (time.monotonic() - start)


def environment(home):
    home.mkdir(mode=0o700)
    env = child_environment()
    env.update(HOME=str(home), TMPDIR=str(home), XDG_RUNTIME_DIR=str(home), XDG_STATE_HOME=str(home / 'state'),
               XDG_CONFIG_HOME=str(home / 'config'),
               XDG_CACHE_HOME=str(home / 'cache'), XDG_DATA_HOME=str(home / 'data'))
    return env


def fixture(binary, root, env):
    state = root / 'state'
    cli_json(binary, state, ['repo', 'init', '--local', root / 'gallery.git'], env, root)
    image = root / 'preview.png'
    image.write_bytes(make_png(SEED, 1, 2560, 1600))
    cli_json(binary, state, ['add', '--hash', image], env, root)
    cli_json(binary, state, ['commit', '-m', 'preview fixture'], env, root)
    return state


def browser(binary, state, env, count, original=None):
    t = time.monotonic()
    p = subprocess.Popen([binary, '--state-dir', state, '--port', '0', '--no-open'],
                         stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
    try:
        url = read_server_startup(p, t + 15, state)
        stats = {}
        if original is not None:
            _, _, html = http_read(url + '/')
            stats['shell_ms'] = elapsed(t)
            require(b'id="gallery"' in html, 'missing gallery shell')
        _, _, data = http_read(url + '/api/state')
        stats['browser_ms'] = elapsed(t)
        assets = validate_state(json.loads(data), count)
        stats['browser_pss_mib'] = next(int(s.split()[1]) / 1024 for s in
            Path(f'/proc/{p.pid}/smaps_rollup').read_text().splitlines() if s.startswith('Pss:'))
        if original is not None:
            endpoint = url + '/api/assets/' + assets[0]['asset']['id'] + '/image'
            for key in ('generate', 'cached', 'original'):
                t = time.monotonic()
                _, headers, body = http_read(endpoint + ('' if key == 'original' else '?variant=thumb'))
                stats[key + '_ms'] = elapsed(t)
                if key == 'original':
                    require(body == original, 'incorrect original image')
                else:
                    require(headers['content-type'] == 'image/webp' and body[8:12] == b'WEBP', 'not a thumbnail')
                    if key == 'generate':
                        thumbnail = body
                    else:
                        require(body == thumbnail, 'thumbnail changed')
        return stats
    finally:
        stop_server(p)


def desktop(command, env, display, sampler):
    from PIL import Image
    from Xlib import X, error
    root = display.screen().root
    pid_atom = display.intern_atom('_NET_WM_PID')
    stats = {}
    t = time.monotonic()
    p = subprocess.Popen(command, env=env, stdout=subprocess.DEVNULL, start_new_session=True)
    try:
        while elapsed(t) < 15000:
            require(p.poll() is None, f'desktop quit before a frame appeared (exit {p.returncode})')
            for w in root.query_tree().children:
                try:
                    prop = w.get_full_property(pid_atom, X.AnyPropertyType)
                    if not prop or prop.value[0] != p.pid or w.get_attributes().map_state != X.IsViewable:
                        continue
                    g = w.get_geometry()
                    # PicGo starts with a floating 64px uploader; its 800px
                    # preferences window stays hidden. Record what was visible.
                    icon = command[0].name == 'AppRun' and (g.width, g.height) == (64, 64)
                    if not icon and (g.width < 380 or g.height < 400):
                        continue
                    stats.setdefault('mapped_ms', elapsed(t))
                    stats['width'] = g.width
                    stats['height'] = g.height
                    pixels = w.get_image(0, 0, g.width, g.height, X.ZPixmap, 0xffffffff)
                except (error.BadWindow, error.BadDrawable, error.BadMatch):
                    continue
                img = Image.frombytes('RGB', (g.width, g.height), pixels.data, 'raw', 'BGRX')
                colors = img.resize((160, 100), Image.Resampling.BOX).getcolors(16000)
                if icon or (len(colors) > 34 and sum(n for n, c in colors if max(c) < 150) >= 9):
                    if not icon:
                        stats['frame_ms'] = elapsed(t)
                    time.sleep(1.1)
                    readings = [sampler['_pss_kib'](proc) for proc in sampler['_snapshot_tree'](p.pid)]
                    require(None not in readings, 'PSS unavailable')
                    stats['desktop_pss_mib'] = sum(readings) / 1024
                    return stats
            time.sleep(.01)
        raise TimeoutError(f'no desktop content: {stats}')
    finally:
        # Electron may restart itself on SIGTERM and race profile cleanup.
        # The profile and the entire process group belong to this sample.
        try:
            os.killpg(p.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        p.wait(timeout=5)


def gallery(binaries, root, env, dataset, count, deep):
    state = root / 'state'
    shutil.copytree(dataset / 'state', state)
    cfg = json.loads((state / 'config.json').read_text())
    require(cfg['backend'] == 'localgit' and Path(cfg['path']) == dataset / 'gallery.git', 'expected local benchmark')
    stats = browser(binaries / 'touko-browser', state, env, count)
    cli = binaries / 'touko'
    for args in ([['find', 'bench'], ['verify'], ['reindex']] if deep else [['find', 'bench']]):
        seconds, cmd, result = cli_call(cli, state, args, env, root)
        doc = decode_json(cmd, result)
        n = len(doc['assets']) if args[0] == 'find' else doc.get('asset_count', doc.get('assets'))
        require(n == count, f'incorrect count for {args}')
        stats[args[0] + '_ms'] = seconds * 1000
    for n in (1, 10):
        images = sorted((dataset / 'batch').glob('*.png'))[:n]
        require(len(images) == n, 'prepare with --batch 10')
        seconds, cmd, result = cli_call(cli, state, ['add', '--hash', *images], env, root)
        decode_json(cmd, result)
        require(len(cli_json(cli, state, ['status'], env, root)['changes']) == n, 'wrong batch')
        stats[f'add{n}_ms'] = seconds * 1000
        cli_json(cli, state, ['reset', '--staged'], env, root)
    return stats


def summary(samples):
    result = {}
    for key in samples[0]:
        if not all(key in sample for sample in samples):
            continue
        values = sorted(s[key] for s in samples)
        result[key] = [round(statistics.median(values), 3), round(values[math.ceil(.95 * len(values))-1], 3)]
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('builds', nargs='+', type=Path, help='directories containing make all outputs')
    parser.add_argument('--repeat', type=int, default=5)
    parser.add_argument('--desktop', action='store_true', help='requires private Xvfb, python-xlib and Pillow')
    parser.add_argument('--picgo', type=Path, help='extracted, verified PicGo AppDir for --desktop')
    parser.add_argument('--dataset', type=Path, help='benchmark.py datasets/N directory instead of one-image startup')
    parser.add_argument('--deep', action='store_true', help='include verify and reindex on the supplied dataset')
    args = parser.parse_args()
    require(args.repeat > 0, 'repeat must be positive')
    if args.desktop:
        from Xlib.display import Display
        display = Display()
        sampler = runpy.run_path(str(Path(__file__).with_name('desktop-memory.py')))
    builds = [b.resolve() for b in args.builds]
    if args.picgo:
        require(args.desktop and not args.dataset, 'PicGo AppDir requires desktop mode')
        builds.append(args.picgo.resolve())
    samples = {b: [] for b in builds}
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        if not args.dataset:
            state = fixture(builds[0] / 'touko', work, environment(work / 'setup'))
            original = (work / 'preview.png').read_bytes()
        for i in range(args.repeat):
            for build in builds[::1 if i % 2 == 0 else -1]:
                with tempfile.TemporaryDirectory(dir=work) as directory:
                    root = Path(directory)
                    env = environment(root / 'home')
                    if args.dataset:
                        stats = gallery(build, root, env, args.dataset.resolve(), int(args.dataset.name), args.deep)
                    elif args.desktop:
                        if args.picgo and build == args.picgo.resolve():
                            env['APPDIR'] = str(build)
                            command = [build / 'AppRun', '--ozone-platform=x11']
                        else:
                            command = [build / 'touko-desktop', '--state-dir', shutil.copytree(state, root / 'state')]
                        stats = desktop(command, env, display, sampler)
                    else:
                        t = time.monotonic()
                        subprocess.check_output([build / 'touko', '--version'], env=env, timeout=10)
                        stats = {'cli_ms': elapsed(t)}
                        stats.update(browser(build / 'touko-browser', shutil.copytree(state, root / 'state'), env, 1, original))
                    samples[build].append(stats)
    report = {}
    for build in builds:
        files = {p.name: {'bytes': p.stat().st_size, 'sha256': hashlib.sha256(p.read_bytes()).hexdigest()}
                 for p in (build / 'touko', build / 'touko-browser', build / 'touko-desktop', build / 'PicGo') if p.is_file()}
        report[str(build)] = {'binaries': files, 'samples': samples[build], 'p50_p95': summary(samples[build])}
    print(json.dumps(report, indent=2))


if __name__ == '__main__':
    main()
