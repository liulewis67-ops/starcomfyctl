"""Run on a trusted self-hosted machine with huggingface_hub installed."""
import argparse,json,shutil
from pathlib import Path
from huggingface_hub import hf_hub_download
manifest=json.loads((Path(__file__).resolve().parents[1] / 'models.json').read_text())
cli=argparse.ArgumentParser()
cli.add_argument('preset',choices=manifest)
cli.add_argument('models',type=Path)
args=cli.parse_args()
for rel,url in manifest[args.preset].items():
    dest=args.models/rel
    print(dest,flush=True)
    if dest.exists():
        print('Existing file skipped. Verify independently.')
        continue
    repo,name=url.removeprefix('https://huggingface.co/').split('/resolve/main/')
    src=Path(hf_hub_download(repo_id=repo,filename=name))
    dest.parent.mkdir(parents=True,exist_ok=True)
    tmp=dest.with_suffix('.part')
    shutil.copyfile(src,tmp)
    if tmp.stat().st_size!=src.stat().st_size: raise IOError(rel)
    tmp.replace(dest)
