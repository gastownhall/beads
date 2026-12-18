"""blconfig.py: the settings every Python script and page generator reads (config/README.md).

The shell scripts export them through scripts/paths.sh; a program started by hand gets the same values here, from
config/project.env and this machine's file in config/machines/. A value already in the environment wins.
  ROOT     this repository          DATA     flow data (jobs.tsv, running.tsv, usage.csv, snapshot/, the pages)
  HOME     the project's folder     OUT      the project's work folder (land-queue.txt, build-runs/, cut.lock)
  TRACKER  the tracker folder       REGISTER the action register file      PREFIX  the letter before an action number
"""
import os, re, socket, glob

ROOT = os.environ.get('BL_ROOT') or os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
CONFIG = os.environ.get('BL_CONFIG') or os.path.join(ROOT, 'config')

def _load(path):
    try: lines = open(path, encoding='utf-8').read().splitlines()
    except OSError: return
    home = os.path.expanduser('~').replace(chr(92), '/')
    for l in lines:
        m = re.match(r'^([A-Z0-9_]+)=(.*)$', l.strip())
        if not m or m[1] == 'HOSTNAMES' or not m[2]: continue
        v = m[2].replace('$HOME', home); v = home + v[1:] if v.startswith('~') else v
        os.environ.setdefault(m[1], v)

def _machine_file():
    one = os.path.join(os.path.dirname(os.path.abspath(__file__)), 'paths.env')
    if os.path.exists(one): return one
    if os.environ.get('BL_PATHS_MACHINE'): return os.path.join(CONFIG, 'machines', os.environ['BL_PATHS_MACHINE'] + '.env')
    h = socket.gethostname().lower()
    for f in sorted(glob.glob(os.path.join(CONFIG, 'machines', '*.env'))):
        try: t = open(f, encoding='utf-8').read()
        except OSError: continue
        m = re.search(r'^HOSTNAMES=(.*)$', t, re.M)
        if m and h in [x.strip().lower() for x in m[1].split(',')]: return f
    return os.path.join(CONFIG, 'machines', 'this-pc.env')

_load(_machine_file()); _load(os.path.join(CONFIG, 'project.env'))

def need(name):
    v = os.environ.get(name)
    if not v: raise SystemExit(f"{name} is not set: fill in config/project.env and config/machines/*.env (see config/README.md)")
    return v

HOME = need('BL_HOME'); OUT = os.environ.get('BL_OUT') or HOME; DATA = need('BL_DATA')
TRACKER = os.environ.get('BL_TRACKER', '')
BASH = os.environ.get('BL_BASH', 'bash')
BD = (os.environ.get('BL_BD') or os.path.join(ROOT, 'bin', 'bd.sh')).replace(chr(92), '/')   # the tracker wrapper
PC2 = os.environ.get('BL_PC2_NAME') or 'pc2'   # the second PC's name in the data files
REGISTER = os.environ.get('BL_REGISTER') or os.path.join(HOME, 'ACTION-REGISTER.md')
PREFIX = os.environ.get('BL_ACTION_PREFIX', 'A')
PROJECT = os.environ.get('BL_PROJECT', 'Project')
BRANCH_PREFIX = os.environ.get('BL_BRANCH_PREFIX', 'job')
def home_file(env, default): return os.environ.get(env) or os.path.join(HOME, default)
os.makedirs(DATA, exist_ok=True)
