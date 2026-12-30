"""starcomfyctl contract 1.0 smoke tests. Python 3.11+, no third-party modules.
Run only a trusted build. No GPU, external API or live Drive account required.
"""
import argparse
import base64
import concurrent.futures
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PNG = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")

def require(condition, message):
    if not condition:
        raise AssertionError(message)

def check_response(raw, rc, expected, code=None):
    require(rc == expected, f"exit {rc}, expected {expected}")
    require(raw.endswith(b"\n") and raw.count(b"\n")==1 and b"\r" not in raw, "stdout framing")
    def reject(value):
        raise ValueError(value)
    obj=json.loads(raw.decode("utf-8"),parse_constant=reject)
    require(type(obj["schema_version"]) is int and obj["schema_version"]==1,"schema_version")
    require(obj["ok"] is (rc==0),"ok vs exit")
    if rc==0:
        require(isinstance(obj["data"],dict) and isinstance(obj["warnings"],list) and "error" not in obj,"success envelope")
    else:
        e=obj["error"]
        require("data" not in obj and e["code"]==code and type(e["retryable"]) is bool and
                "job_id" in e and e["message"] and e["next_action"],"error envelope")
    return obj

class Handler(BaseHTTPRequestHandler):
    def log_message(self,*args): pass
    def reply(self,data,status=200):
        body=json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Type","application/json")
        self.send_header("Content-Length",str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path=self.path.split("?")[0]
        if path=="/system_stats":
            self.reply({"system":{},"devices":[{"name":"cuda:0 NVIDIA L4","type":"cuda","index":0,
                          "vram_total":24*1024**3,"vram_free":22*1024**3}]})
        elif path=="/object_info":
            self.reply(self.server.nodes)
        elif path=="/queue": self.reply(dict(queue_running=[],queue_pending=[]))
        elif path.startswith("/history/"): self.reply({})
        else: self.reply({},404)

    def do_POST(self):
        if self.path!="/prompt":
            self.reply({},404)
            return
        body=json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        with self.server.guard:
            self.server.posts.append(body)
            drop=self.server.drop
        if drop:
            self.close_connection=True
            self.connection.shutdown(socket.SHUT_RDWR)
            self.connection.close()
        else:
            self.reply({"prompt_id":"f44cd62b-5f97-41c2-8c88-e5ac7efa34bb","number":0,"node_errors":{}})

def build_metadata():
    names=("UNETLoader","CLIPLoader","VAELoader","EmptyLatentImage","CLIPTextEncode",
           "ConditioningZeroOut","KSampler","VAEDecode","SaveImage")
    result={k:dict(name=k,input=dict(required={},optional={}),output=[],output_node=k=="SaveImage") for k in names}
    for name,field,value in [
        ("UNETLoader","unet_name","krea2_turbo_fp8_scaled.safetensors"),
        ("CLIPLoader","clip_name","qwen3vl_4b_fp8_scaled.safetensors"),
        ("CLIPLoader","type","krea2"),("VAELoader","vae_name","qwen_image_vae.safetensors")]:
        result[name]["input"]["required"][field]=[[value]]
    return result

def run(binary,root,server):
    work=root/"work space"
    hub=root/"test-hub"
    for d in [work/"assets",work/"outputs",work/"workflows",hub/"inbox",hub/"output",root/"home"]:
        d.mkdir(parents=True,exist_ok=True)
    for name in ["a.png","b.png","c.png"]: (work/"assets"/name).write_bytes(PNG)
    cfg=root/"home"/"config.toml"
    cfg.write_text(f'''schema_version = 1
[defaults]
profile = "test-l4"
generate = "krea2"
edit = "qwen"
video = "wan22"
[paths]
workspace = "{work.as_posix()}"
inputs = ["assets"]
outputs = "outputs"
workflows = "workflows"
[profiles.test-l4]
backend = "drive"
gpu = "l4"
contract = "v2"
hub = "{hub.as_posix()}"
[profiles.test-a100]
backend = "drive"
gpu = "a100"
contract = "v2"
hub = "{hub.as_posix()}"
[profiles.test-http]
backend = "http"
gpu = "l4"
url = "http://127.0.0.1:{server.server_port}"
''',encoding="utf-8")
    import tomllib
    tomllib.loads(cfg.read_text("utf-8"))
    env={k:v for k,v in os.environ.items() if k.upper() in {"PATH","PATHEXT","SYSTEMROOT","WINDIR","TEMP","TMP","LANG","LC_ALL","COMSPEC"}}
    for key in ("STARCOMFYCTL_HOME","HOME","USERPROFILE","APPDATA","LOCALAPPDATA"):
        env[key]=str(root/"home")
    env["NO_PROXY"]="*"
    def call(*args,rc=0,code=None):
        p=subprocess.run([str(binary),*args,"--json"],capture_output=True,cwd=root,env=env,timeout=25)
        try: return check_response(p.stdout,p.returncode,rc,code)
        except Exception as ex: raise AssertionError(f"failed {args}: {ex}") from ex
    v=call("version")["data"]
    require(v["name"]=="starcomfyctl" and v["contract_version"]=="1.0","version")
    call("generate","--prompt","a","--prompt-file","assets/t.txt",rc=2,code="INVALID_ARGUMENT")
    call("generate","--prompt","a","--seed","0","--seed","1",rc=2,code="INVALID_ARGUMENT")
    routes=[("generate","krea2",0,"krea2_gen"),("generate","flux",0,"flux_gen"),
            ("edit","qwen",1,"qwen_edit"),("video","wan22",0,"wan22_t2v"),
            ("video","wan22",1,"wan22_i2v")]+[("generate","krea2",i,"krea2_style") for i in (1,2,3)]
    available={x["name"] for x in call("workflow","list")["data"]["items"]}
    for gpu in ["l4","a100"]:
        for action,model,n,base in routes:
            args=[action,"--profile","test-"+gpu,"--model",model,"--prompt","古城","--seed","0","--dry-run"]
            for letter in "abc"[:n]: args+=["--image",f"assets/{letter}.png"]
            plan=call(*args)["data"]
            name=base+"_"+gpu
            require(name in available and plan["workflow"]==name and plan["image_count"]==n and
                    plan["dry_run"] is True and plan["seed"]==0 and "job_id" not in plan and
                    "remote_id" not in plan and plan["backend"]=="drive",name)
    require(not list((hub/"inbox").iterdir()) and not call("jobs","list")["data"]["items"],"dry-run side effects")
    print("PASS 16 routes, validation, dry-run")
    args=["generate","--profile","test-l4","--image","assets/a.png","--image","assets/b.png",
          "--seed","0","--request-id","drive-01","--prompt","古城"]
    j=call(*args)["data"]
    jid=j["job_id"]
    require(re.fullmatch("[0-9a-f]{32}",jid) and j["status"]=="STAGED" and j["next_action"]=="RUN_NOTEBOOK","drive job")
    d=hub/"inbox"/jid
    request=json.loads((d/"request.json").read_text("utf-8"))
    require(request==dict(image_count=2,workflow="krea2_style_l4",prompt="古城",negative="",seed=0),"Drive fields")
    require(all((d/n).is_file() for n in ("input.png","input2.png")),"Drive images")
    reused=call(*args)
    require(reused["data"]["job_id"]==jid and "REQUEST_REUSED" in reused["warnings"],"reuse")
    call(*args[:-1],"新图",rc=8,code="REQUEST_CONFLICT")
    require(len(list((hub/"inbox").iterdir()))==1,"one Drive task")
    require(call("jobs","list","--request-id","drive-01")["data"]["items"][0]["job_id"]==jid,"lookup")
    require(call("wait",jid)["data"]["status"]=="STAGED","manual handoff")
    call("fetch",jid,rc=6,code="NOT_READY")
    out=hub/"output"/jid
    out.mkdir()
    (out/"test.png").write_bytes(PNG)
    require(call("wait",jid,"--wait-for-output","--timeout","15s")["data"]["status"]=="AVAILABLE","drive sync")
    for reuse in (False,True):
        item=call("fetch",jid)["data"]["artifacts"][0]
        target=Path(item["path"])
        require(target.is_absolute() and target.resolve().is_relative_to((work/"outputs"/jid).resolve())
                and target.read_bytes()==PNG and item["bytes"]==len(PNG)
                and item["sha256"]==hashlib.sha256(PNG).hexdigest() and item["reused"] is reuse,"artifact")
    print("PASS Drive handoff, lookup, reuse, conflict, fetch")
    args=["generate","--profile","test-http","--model","krea2","--prompt","城门","--request-id","http-01"]
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
        results=list(pool.map(lambda _:call(*args)["data"],range(3)))
    require(len({r["job_id"] for r in results})==1 and len(server.posts)==1,"concurrent deduplication")
    require(all(r["seed"]==results[0]["seed"] for r in results),"seed stability")
    require(server.posts[0]["client_id"] and isinstance(server.posts[0]["prompt"],dict),"HTTP payload")
    server.drop=True
    args[-1]="http-02"
    error=call(*args,rc=8,code="SUBMISSION_UNKNOWN")["error"]
    require(error["retryable"] is False and error["next_action"]=="RECONCILE","unknown policy")
    require(call("jobs","show",error["job_id"])["data"]["status"]=="UNKNOWN","persist unknown")
    require(call(*args)["data"]["status"]=="UNKNOWN" and len(server.posts)==2,"no duplicate POST")
    print("PASS HTTP concurrency, ambiguous POST, recovery")

def main():
    cli=argparse.ArgumentParser()
    cli.add_argument("--binary",type=Path,required=True)
    opts=cli.parse_args()
    binary=opts.binary.resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="starcomfyctl-") as folder, ThreadingHTTPServer(("127.0.0.1",0),Handler) as server:
        server.posts=[]
        server.guard=threading.Lock()
        server.drop=False
        server.nodes=build_metadata()
        t=threading.Thread(target=server.serve_forever,daemon=True)
        t.start()
        try: run(binary,Path(folder),server)
        finally:
            server.shutdown()
            t.join()
if __name__=="__main__": main()
