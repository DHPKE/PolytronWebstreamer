#!/usr/bin/env python3
"""Makes nmos_model.json from the published NMOS class files.

    git clone -b v1.0.x https://github.com/AMWA-TV/ms-05-02
    git clone https://github.com/AMWA-TV/nmos-control-feature-sets
    python3 build.py <folder with both> ../../nmos_model.json
"""
import glob
import json
import sys

source, out = sys.argv[1:3]
primitives = {  # only in the text of MS-05-02
    "NcBoolean": "Boolean", "NcInt16": "16-bit integer", "NcInt32": "32-bit integer", "NcInt64": "64-bit integer",
    "NcUint16": "16-bit unsigned integer", "NcUint32": "32-bit unsigned integer", "NcUint64": "64-bit unsigned integer",
    "NcFloat32": "32-bit unrestricted float", "NcFloat64": "64-bit unrestricted double", "NcString": "UTF-8 string"}
classes = []
datatypes = [{"description": d + " primitive type", "name": n, "type": 0, "constraints": None} for n, d in primitives.items()]


def read(kind):
    for folder in "ms-05-02/models", "nmos-control-feature-sets/monitoring/models":
        for name in sorted(glob.glob(f"{source}/{folder}/{kind}/*.json")):
            with open(name, encoding="utf-8") as f:
                yield json.load(f)


classes += sorted(read("classes"), key=lambda c: c["classId"])
datatypes += read("datatypes")


def lines(items):
    return ",\n".join(json.dumps(x, ensure_ascii=False, separators=(",", ":")) for x in items)


about = ("AMWA MS-05-02 v1.0 and NMOS Control Feature Sets (monitoring), Apache License 2.0, (c) AMWA; "
         "unchanged but for the layout, primitives added from the text of MS-05-02")
with open(out, "w", encoding="utf-8", newline="\n") as f:
    f.write(f'{{"source":{json.dumps(about)},\n"classes":[\n{lines(classes)}\n],\n"datatypes":[\n{lines(datatypes)}\n]}}\n')
