#!/usr/bin/env python3
"""Install a private DoH resolver and an AI HTTPS relay on a clean Ubuntu VPS."""

import argparse
import base64
import getpass
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import socket
import struct
import subprocess
import sys
import time


ROOT = Path("/opt/kombain-ai")
IMAGES = {
    "adguard": "adguard/adguardhome:v0.107.80",
    "xray": "ghcr.io/xtls/xray-core:26.2.6",
    "nginx": "nginx:stable",
}
DOMAINS = (
    ".gemini.google.com", "accounts.google.com", "ogs.google.com",
    "aistudio.google.com", "notebooklm.google.com",
    ".generativelanguage.googleapis.com", ".proactivebackend-pa.googleapis.com",
    ".robinfrontend-pa.googleapis.com", ".signaler-pa.googleapis.com",
    ".optimizationguide-pa.googleapis.com", ".clients6.google.com",
    ".claude.ai", ".claude.com", ".claudeusercontent.com", ".anthropic.com",
    ".chatgpt.com", ".openai.com", ".oaistatic.com", ".oaiusercontent.com",
    ".oaiastatsig.com", ".openaimerge.com", ".copilot.com",
    ".copilot.microsoft.com", ".copilot.cloud.microsoft",
    ".substrate.office.com", ".workos.com", ".workoscdn.com",
    "workos.imgix.net", "challenges.cloudflare.com", ".sendgrid.net",
    ".intercom.io", ".intercomcdn.com", "js.stripe.com", ".ingest.sentry.io",
    "rum.browser-intake-datadoghq.com", ".humb.apple.com",
)


def run(*args, capture=False, data=None, silent=False):
    return subprocess.run(
        args, check=True, input=data,
        stdout=subprocess.PIPE if capture else subprocess.DEVNULL if silent else None,
        stderr=subprocess.DEVNULL if silent else None,
    ).stdout


def write(path, content):
    path.write_text(content, encoding="utf-8")
    path.chmod(0o600)


def write_json(path, content):
    write(path, json.dumps(content, indent=2) + "\n")


def adguard_config(public_ip, client, password_hash):
    names = [name.lstrip(".") for name in DOMAINS]
    names += ["*" + name for name in DOMAINS if name.startswith(".")]
    no_alternate_addresses = [
        (f"||{name[1:]}^" if name.startswith(".")
         else f"/^{re.escape(name)}$/")
        + "$dnstype=AAAA|HTTPS|SVCB,dnsrewrite=NOERROR;;"
        for name in DOMAINS
    ]
    return {
        "schema_version": 34,
        "http": {
            "address": "127.0.0.1:3000",
            "doh": {
                "insecure_enabled": True,
                "routes": ["GET /dns-query/{ClientID}", "POST /dns-query/{ClientID}"],
            },
        },
        "users": [{"name": "admin", "password": password_hash}],
        "dns": {
            "bind_hosts": ["127.0.0.1"],
            "port": 5353,
            "upstream_dns": ["https://cloudflare-dns.com/dns-query"],
            "bootstrap_dns": ["1.1.1.1", "1.0.0.1"],
            "allowed_clients": [client],
        },
        "tls": {"enabled": False},
        "filtering": {
            "protection_enabled": True,
            "filtering_enabled": True,
            "rewrites_enabled": True,
            "rewrites": [
                {"domain": name, "answer": public_ip, "enabled": True}
                for name in names
            ],
        },
        "filters": [{
            "enabled": True, "name": "AdGuard DNS filter", "id": 1,
            "url": "https://adguardteam.github.io/HostlistsRegistry/assets/filter_1.txt",
        }],
        "user_rules": no_alternate_addresses,
        "clients": {"persistent": [{"name": "Устройство", "ids": [client],
                                    "use_global_settings": True,
                                    "use_global_blocked_services": True}]},
    }


def xray_config(proxy_ip, port, user, password):
    return {
        "log": {"loglevel": "warning"},
        "inbounds": [{
            "tag": "ai-in", "listen": "127.0.0.1", "port": 19443,
            "protocol": "dokodemo-door",
            "settings": {"address": "127.0.0.1", "port": 443, "network": "tcp"},
            "sniffing": {"enabled": True, "destOverride": ["tls"], "routeOnly": False},
        }],
        "outbounds": [
            {"tag": "block", "protocol": "blackhole"},
            {"tag": "paid-socks5", "protocol": "socks", "settings": {"servers": [{
                "address": proxy_ip, "port": port,
                "users": [{"user": user, "pass": password}],
            }]}},
        ],
        "routing": {"domainStrategy": "AsIs", "rules": [{
            "type": "field", "inboundTag": ["ai-in"],
            "domain": [("domain:" if name.startswith(".") else "full:")
                       + name.lstrip(".") for name in DOMAINS],
            "outboundTag": "paid-socks5",
        }]},
    }


def nginx_config(domain, client, cidrs):
    ai_hosts = "\n".join(f"        {name} ai;" for name in DOMAINS)
    if cidrs:
        ai_access = "default 0;\n        127.0.0.1/32 1;\n"
        ai_access += "\n".join(f"        {cidr} 1;" for cidr in cidrs
                               if cidr != "127.0.0.1/32")
    else:
        ai_access = "default 1;"
    return f"""worker_processes auto;
error_log /dev/stderr warn;
events {{ worker_connections 1024; }}

stream {{
    geo $ai_allowed {{
        {ai_access}
    }}
    map $ssl_preread_server_name $service {{
        hostnames;
        default unknown;
        {domain} doh;
{ai_hosts}
    }}
    map "$service:$ai_allowed" $backend {{
        default "";
        "doh:0" 127.0.0.1:8443;
        "doh:1" 127.0.0.1:8443;
        "ai:1" 127.0.0.1:19443;
    }}
    limit_conn_zone $binary_remote_addr zone=per_ip:10m;
    server {{
        listen 0.0.0.0:443;
        ssl_preread on;
        limit_conn per_ip 32;
        proxy_connect_timeout 8s;
        proxy_timeout 120s;
        proxy_pass $backend;
    }}
}}

http {{
    access_log off;
    error_log /dev/stderr crit;
    server {{
        listen 127.0.0.1:8443 ssl;
        server_name {domain};
        ssl_certificate /etc/letsencrypt/live/{domain}/fullchain.pem;
        ssl_certificate_key /etc/letsencrypt/live/{domain}/privkey.pem;
        ssl_protocols TLSv1.2 TLSv1.3;
        location = /dns-query/{client} {{
            proxy_pass http://127.0.0.1:3000;
            proxy_set_header Host $host;
            proxy_set_header X-Forwarded-Proto https;
        }}
        location / {{ return 404; }}
    }}
}}
"""


def name_end(packet, offset):
    while True:
        size = packet[offset]
        if size == 0:
            return offset + 1
        if size & 0xC0 == 0xC0:
            return offset + 2
        if size > 63:
            raise ValueError("Некорректный DNS-ответ.")
        offset += size + 1


def doh_query(domain, client, name, qtype=1):
    header = struct.pack("!6H", 0x5391, 0x0100, 1, 0, 0, 0)
    labels = b"".join(bytes([len(part)]) + part.encode("ascii") for part in name.split("."))
    query = base64.urlsafe_b64encode(
        header + labels + b"\0" + struct.pack("!HH", qtype, 1)
    ).rstrip(b"=").decode()
    answer = run(
        "curl", "-q", "--config", "-", "--noproxy", "*",
        "--resolve", f"{domain}:443:127.0.0.1",
        "-fsS", "--max-time", "8", "-H", "Accept: application/dns-message",
        data=f'url = "https://{domain}/dns-query/{client}?dns={query}"\n'.encode(),
        capture=True,
    )
    txid, flags, questions, count, _, _ = struct.unpack_from("!6H", answer)
    if txid != 0x5391 or questions != 1 or flags & 0x800F != 0x8000:
        raise ValueError("DoH вернул ошибку DNS.")
    offset = name_end(answer, 12) + 4
    ips = []
    for _ in range(count):
        offset = name_end(answer, offset)
        kind, cls, _, length = struct.unpack_from("!HHIH", answer, offset)
        offset += 10
        if kind == cls == 1 and length == 4:
            ips.append(str(ipaddress.IPv4Address(answer[offset:offset + 4])))
        offset += length
    return ips, count


def preflight(args):
    if os.geteuid() != 0:
        raise ValueError("Запусти установщик через sudo.")
    if not re.search(r"^ID=ubuntu$", Path("/etc/os-release").read_text(), re.M):
        raise ValueError("Установщик рассчитан на Ubuntu.")
    if ROOT.exists():
        raise ValueError(f"{ROOT} уже существует. Чистая установка остановлена.")
    if not re.fullmatch(r"(?=.{1,253}$)(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}", args.domain):
        raise ValueError("Нужен полный DNS-домен, например dns.example.org.")
    if any(args.domain == d.lstrip(".") or (d.startswith(".") and args.domain.endswith(d))
           for d in DOMAINS):
        raise ValueError("Для DoH нужен собственный домен.")
    if not 1 <= args.proxy_port <= 65535:
        raise ValueError("Порт прокси должен быть от 1 до 65535.")
    addresses = {entry[4][0] for entry in socket.getaddrinfo(
        args.domain, 443, type=socket.SOCK_STREAM)}
    if addresses != {args.public_ip}:
        raise ValueError("Домен должен иметь только публичный IPv4 этого VPS.")
    for port in (80, 443, 3000, 5353, 8443, 19443):
        with socket.socket() as test:
            try:
                test.bind(("0.0.0.0" if port in (80, 443) else "127.0.0.1", port))
            except OSError as error:
                raise ValueError(f"TCP-порт {port} занят или недоступен.") from error
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as test:
        try:
            test.bind(("127.0.0.1", 5353))
        except OSError as error:
            raise ValueError("UDP-порт 5353 занят или недоступен.") from error


def docker_args(volumes, user=None):
    args = ["--network", "host"]
    if user:
        args += ["--user", user]
    for source, target, readonly in volumes:
        args += ["--mount", f"type=bind,src={source},dst={target}"
                 + (",readonly" if readonly else "")]
    return args


def smoke_test(args, client):
    for _ in range(12):
        try:
            rewritten, _ = doh_query(args.domain, client, "gemini.google.com")
            break
        except (subprocess.CalledProcessError, ValueError, struct.error, IndexError):
            time.sleep(1)
    else:
        raise ValueError("DoH не ответил.")
    if set(rewritten) != {args.public_ip}:
        raise ValueError("DNS-перезапись Gemini вернула неожиданный адрес.")
    for qtype in (28, 64, 65):
        _, count = doh_query(args.domain, client, "gemini.google.com", qtype)
        if count:
            raise ValueError(f"Для Gemini ожидается пустой ответ DNS на тип {qtype}.")
    regular, _ = doh_query(args.domain, client, "example.org")
    if not regular or args.public_ip in regular:
        raise ValueError("Не прошла проверка обычного DNS.")
    denied = run(
        "curl", "-q", "--noproxy", "*", "--resolve", f"{args.domain}:443:127.0.0.1",
        "-sS", "--max-time", "8", "-o", "/dev/null", "-w", "%{http_code}",
        f"https://{args.domain}/dns-query", capture=True,
    ).decode()
    if denied != "404":
        raise ValueError("Публичный DoH без ClientID должен отвечать 404.")
    run(
        "curl", "-q", "--noproxy", "*", "--resolve", "gemini.google.com:443:127.0.0.1",
        "-fsS", "--max-time", "25", "-o", "/dev/null", "-w",
        "Gemini через Nginx → Xray → SOCKS5: HTTP %{http_code}\n",
        "https://gemini.google.com/",
    )


def install(args):
    os.umask(0o077)
    preflight(args)
    user = input("Логин SOCKS5: ").strip()
    password = getpass.getpass("Пароль SOCKS5: ")
    if not re.fullmatch(r"[A-Za-z0-9_.-]+", user) or not re.fullmatch(r"[A-Za-z0-9_.-]+", password):
        raise ValueError("Для этого установщика логин и пароль SOCKS5 должны состоять из букв, цифр, точки, дефиса или подчёркивания.")
    admin = getpass.getpass("Пароль админки AdGuard (12+ символов): ")
    if len(admin) < 12 or admin != getpass.getpass("Повтори пароль админки: "):
        raise ValueError("Пароли админки не совпали или слишком короткие.")
    if len(admin.encode("utf-8")) > 72:
        raise ValueError("Пароль админки должен занимать не больше 72 байт.")

    run("apt-get", "update")
    run("apt-get", "install", "-y", "docker.io", "certbot", "curl", "apache2-utils", "ca-certificates")
    run("systemctl", "enable", "--now", "docker")
    proxy = f"{args.proxy_ip}:{args.proxy_port}"
    run(
        "curl", "-q", "--config", "-", "--noproxy", "", "-fsS",
        "--max-time", "20", "-o", "/dev/null", "https://gemini.google.com/",
        data=f'proxy = "socks5h://{proxy}"\nproxy-user = "{user}:{password}"\n'.encode(),
    )
    digest = run("htpasswd", "-n", "-i", "-B", "-C", "12", "admin",
                 data=(admin + "\n").encode(), capture=True).decode().strip().split(":", 1)[1]
    for image in IMAGES.values():
        run("docker", "pull", image)
    run("certbot", "certonly", "--standalone", "--preferred-challenges", "http",
        "--non-interactive", "--agree-tos", "--email", args.email,
        "--keep-until-expiring", "--cert-name", args.domain, "-d", args.domain)

    ROOT.mkdir(mode=0o700)
    conf = ROOT / "adguard-conf"
    work = ROOT / "adguard-work"
    conf.mkdir()
    work.mkdir()
    client = "ai-" + secrets.token_hex(18)
    write_json(conf / "AdGuardHome.yaml", adguard_config(args.public_ip, client, digest))
    xray = ROOT / "xray.json"
    write_json(xray, xray_config(args.proxy_ip, args.proxy_port, user, password))
    os.chown(xray, 0, 65532)
    xray.chmod(0o640)
    nginx = ROOT / "nginx.conf"
    write(nginx, nginx_config(args.domain, client, args.ai_client_cidr))
    write(ROOT / "access.txt", f"DoH: https://{args.domain}/dns-query/{client}\n"
                              f"Админка: http://127.0.0.1:3000 (через SSH), логин admin\n")

    adg_opts = docker_args([(conf, "/opt/adguardhome/conf", False),
                            (work, "/opt/adguardhome/work", False)])
    xr_opts = docker_args([(xray, "/usr/local/etc/xray/config.json", True)], "65532:65532")
    ng_opts = docker_args([(nginx, "/etc/nginx/nginx.conf", True),
                           ("/etc/letsencrypt", "/etc/letsencrypt", True)])
    adg_cmd = ["--no-check-update", "-c", "/opt/adguardhome/conf/AdGuardHome.yaml",
               "-w", "/opt/adguardhome/work"]
    xr_cmd = ["run", "-config", "/usr/local/etc/xray/config.json"]
    run("docker", "run", "--rm", *adg_opts, IMAGES["adguard"], "--check-config", *adg_cmd)
    run("docker", "run", "--rm", *xr_opts, IMAGES["xray"], "run", "-test", *xr_cmd[1:])
    run("docker", "run", "--rm", *ng_opts, IMAGES["nginx"], "nginx", "-t")

    started = []
    hook = Path("/etc/letsencrypt/renewal-hooks/deploy/kombain-ai-nginx")
    hook_created = False
    try:
        if hook.exists():
            raise ValueError(f"{hook} уже существует.")
        for service, options, command in (
            ("adguard", adg_opts, adg_cmd), ("xray", xr_opts, xr_cmd), ("nginx", ng_opts, []),
        ):
            name = f"kombain-ai-{service}"
            run("docker", "create", "--name", name, "--restart", "unless-stopped",
                *options, IMAGES[service], *command, silent=True)
            started.append(name)
            run("docker", "start", name, silent=True)
        smoke_test(args, client)
        hook.parent.mkdir(parents=True, exist_ok=True)
        hook.write_text(
            '#!/bin/sh\n'
            f'[ "${{RENEWED_LINEAGE:-}}" = "/etc/letsencrypt/live/{args.domain}" ] || exit 0\n'
            'exec docker kill --signal=HUP kombain-ai-nginx\n', encoding="utf-8",
        )
        hook_created = True
        hook.chmod(0o700)
        run("systemctl", "enable", "--now", "certbot.timer")
    except (Exception, KeyboardInterrupt):
        if hook_created:
            hook.unlink(missing_ok=True)
        for name in reversed(started):
            subprocess.run(["docker", "rm", "-f", name], check=False,
                           stdout=subprocess.DEVNULL)
        raise
    print(f"Готово. Адрес DoH и вход в админку: {ROOT / 'access.txt'}")


def public_ipv4(value):
    address = ipaddress.IPv4Address(value)
    if not address.is_global:
        raise argparse.ArgumentTypeError("Нужен публичный IPv4.")
    return str(address)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--domain", required=True, type=str.lower)
    parser.add_argument("--public-ip", required=True, type=public_ipv4)
    parser.add_argument("--email", required=True, help="Адрес аккаунта Let's Encrypt")
    parser.add_argument("--proxy-ip", required=True, type=public_ipv4)
    parser.add_argument("--proxy-port", required=True, type=int)
    parser.add_argument("--ai-client-cidr", action="append", default=[],
                        type=lambda value: str(ipaddress.IPv4Network(value, strict=False)),
                        help="Разрешённая IPv4-сеть для AI-релея. Можно повторять.")
    args = parser.parse_args()
    try:
        install(args)
    except subprocess.CalledProcessError as error:
        sys.exit(f"Установка остановилась: {error.cmd[0]} завершился с кодом {error.returncode}.")
    except (ValueError, OSError) as error:
        sys.exit(f"Установка остановилась: {error}")


if __name__ == "__main__":
    main()
