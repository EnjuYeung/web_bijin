"""Loopback S3-compatible objects for Playwright. Never contacts real storage."""
from datetime import datetime, timezone
from email.utils import format_datetime
from hashlib import md5
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from mimetypes import guess_type
from pathlib import Path
from urllib.parse import parse_qs, unquote, urlsplit
from xml.sax.saxutils import escape

root = Path(__file__).resolve().parents[2] / "photos"
buckets = {
    "gallery": {f.relative_to(root).as_posix(): f.read_bytes() for f in root.rglob("*") if f.is_file()},
    "family": {
        "子目录/云端 日落.jpg": (root / "wide.jpg").read_bytes(),
        "cloud/portrait.jpg": (root / "tall.jpg").read_bytes(),
        "notes.txt": b"Not a photo",
    },
    # Its cross-origin rule names the album only.
    "album-only": {"wide.jpg": (root / "wide.jpg").read_bytes()},
}
# The Origin headers browsers sent for shared or private originals.
origins = []
upload_ids = {}
modified = datetime(2026, 9, 1, tzinfo=timezone.utc)
app_origin = "http://127.0.0.1:18092"


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def send(self, status, body=b"", kind="application/xml", etag=None, cache=None, extra=None):
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        origin = self.headers.get("Origin")
        method = self.headers.get("Access-Control-Request-Method") if self.command == "OPTIONS" else self.command
        if method in ("GET", "HEAD") and (origin == app_origin or not self.path.startswith("/album-only/")):
            self.send_header("Access-Control-Allow-Origin", "*")
        elif origin == app_origin:
            self.send_header("Access-Control-Allow-Origin", origin)
        self.send_header("Access-Control-Allow-Methods", "GET, HEAD, PUT")
        self.send_header("Access-Control-Allow-Headers", "range,content-type,if-none-match,x-amz-meta-bijin-upload")
        self.send_header("Access-Control-Expose-Headers", "ETag, Accept-Ranges, Content-Range")
        if etag:
            self.send_header("ETag", etag)
            self.send_header("Last-Modified", format_datetime(modified, usegmt=True))
        if cache:
            self.send_header("Cache-Control", cache)
        for key, value in (extra or {}).items():
            self.send_header(key, value)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def do_OPTIONS(self):
        if self.headers.get("Access-Control-Request-Method") == "PUT" and self.headers.get("Origin") != app_origin:
            return self.send(403)
        self.send(204)

    def object_request(self):
        path = urlsplit(self.path)
        bucket, _, key = unquote(path.path).lstrip("/").partition("/")
        return bucket, key, parse_qs(path.query, keep_blank_values=True)

    def do_PUT(self):
        bucket, key, query = self.object_request()
        objects = buckets.get(bucket)
        if objects is None:
            return self.send(404)
        if not query.get("X-Amz-Credential", [""])[0].startswith("test-ak/"):
            return self.send(403)
        if key in objects and self.headers.get("If-None-Match") == "*":
            return self.send(412)
        size = int(self.headers["Content-Length"])
        body = self.rfile.read(size)
        if len(body) != size:
            return self.send(400)
        objects[key] = body
        upload_ids[bucket, key] = self.headers.get("X-Amz-Meta-Bijin-Upload", "")
        self.send(200)

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        if self.path == "/origins":
            return self.send(200, json.dumps(origins).encode(), "application/json")
        bucket, key, query = self.object_request()
        if key and "X-Amz-Signature" in query:
            origins.append(self.headers.get("Origin"))
        objects = buckets.get(bucket)
        presigned = query.get("X-Amz-Credential", [""])[0].startswith("test-ak/")
        if "Credential=test-ak/" not in self.headers.get("Authorization", "") and not presigned:
            return self.send(403, b"<Error><Code>InvalidAccessKeyId</Code><Message>Unknown key</Message></Error>")
        if objects is None:
            return self.send(404, b"<Error><Code>NoSuchBucket</Code><Message>Unknown bucket</Message></Error>")
        if not key and "location" in query:
            return self.send(200, b'<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>')
        if not key:
            prefix = query.get("prefix", [""])[0]
            keys = sorted(k for k in objects if k.startswith(prefix))
            items = "".join(f'<Contents><Key>{escape(k)}</Key><LastModified>{modified.isoformat()}</LastModified><ETag>"{md5(objects[k]).hexdigest()}"</ETag><Size>{len(objects[k])}</Size></Contents>' for k in keys)
            body = f'<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>{bucket}</Name><Prefix>{escape(prefix)}</Prefix><KeyCount>{len(keys)}</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>{items}</ListBucketResult>'
            return self.send(200, body.encode())
        if key not in objects:
            return self.send(404, b"<Error><Code>NoSuchKey</Code><Message>Unknown key</Message></Error>")
        data = objects[key]
        kind = query.get("response-content-type", [guess_type(key)[0] or "application/octet-stream"])[0]
        cache = query.get("response-cache-control", [None])[0]
        etag = '"' + md5(data).hexdigest() + '"'
        extra = {"Accept-Ranges": "bytes"}
        if upload_ids.get((bucket, key)):
            extra["X-Amz-Meta-Bijin-Upload"] = upload_ids[bucket, key]
        if self.headers.get("If-Match", etag) != etag:
            return self.send(412, b"<Error><Code>PreconditionFailed</Code></Error>")
        if self.headers.get("If-None-Match") == etag:
            return self.send(304, etag=etag, cache=cache, extra=extra)
        request_range = self.headers.get("Range", "")
        if request_range.startswith("bytes="):
            start, _, stop = request_range[6:].partition("-")
            begin, end = int(start), min(int(stop) if stop else len(data)-1, len(data)-1)
            extra["Content-Range"] = f"bytes {begin}-{end}/{len(data)}"
            return self.send(206, data[begin:end+1], kind, etag, cache, extra)
        self.send(200, data, kind, etag, cache, extra)


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", 18093), Handler).serve_forever()
