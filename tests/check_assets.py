"""Offline consistency check. Run with Python 3.11 or newer."""
import ast,json,tomllib
from pathlib import Path
root=Path(__file__).resolve().parents[1]
read=lambda p:p.read_text(encoding='utf-8')
cfg=tomllib.loads(read(root/'examples/config.example.toml'))
graphs={p.stem:json.loads(read(p)) for p in (root/'workflows').glob('*.json')}
models=json.loads(read(root/'models.json'))
nb=json.loads(read(root/'notebooks/ComfyUI-Colab.ipynb'))
embedded={}
for cell in nb['cells']:
    if cell['cell_type']!='code':continue
    code=''.join(cell['source'])
    compile(code,'notebook','exec')
    for n in ast.parse(code).body:
        if isinstance(n,ast.Assign) and getattr(n.targets[0],'id','') in ('models','graphs'):
            embedded[n.targets[0].id]=ast.literal_eval(n.value)
if embedded!={'models':models,'graphs':graphs} or graphs.keys()!=models.keys() or len(graphs)!=12:
    raise ValueError('Check bundled graphs and model manifest')
for name,g in graphs.items():
    files=set()
    for k,n in g.items():
        for value in n['inputs'].values():
            if isinstance(value,list) and value[0] not in g:raise ValueError((name,k,value))
            if isinstance(value,str) and value.endswith('.safetensors'):files.add(value)
    if files!={Path(p).name for p in models[name]}:raise ValueError(name)
    if name not in read(root/'docs/CLI-CONTRACT.md'):raise ValueError(name)
print('OK: 12 workflows, model manifest, embedded Notebook data and config')
