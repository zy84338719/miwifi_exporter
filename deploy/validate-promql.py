#!/usr/bin/env python3
"""校验 dashboard 与告警规则里引用的指标名 / label 名是否真实存在。

手写 PromQL 时，指标名或 label 名拼错**不会报任何错**——Grafana 面板静默空白，
告警规则静默不触发。等到「面板怎么是空的」「告警怎么不响」时，根因往往只是
把 miwifi_wan_upload_speed 拼成了 miwifi_wan_uploadspeed。

这个脚本把「对着线上真实 /metrics 逐条比对」固化成可重复执行的一步。

用法：

    # 从两台采集机拉真实输出再校验
    python3 deploy/validate-promql.py \
        --metrics /tmp/miwifi-metrics.txt --metrics /tmp/ikuai-metrics.txt

    # 或直接指定采集机（需要能直连）
    python3 deploy/validate-promql.py --fetch 10.10.30.71:9001 --fetch 10.10.10.31:9101

退出码：0 = 全部命中；1 = 有对不上的引用（CI 可据此拦门）。
"""

import argparse
import json
import os
import re
import sys
import urllib.request

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HERE)

# Prometheus 内建标签：不在 exporter 的输出里，但可以合法引用。
PROMETHEUS_BUILTIN_LABELS = {"job", "instance"}

# **目标标签（target label）**：由 Prometheus 的 scrape 配置在抓取时注入，
# 不在 exporter 自己的 /metrics 输出里。
#
# site 就是一个典型的目标标签——它来自 ScrapeConfig 的 static_configs，
# 用来区分家侧(.31)与影棚(.71)两台采集机。校验时必须单独放行，
# 否则会把「目标标签」误判成「指标名写错」。
TARGET_LABELS = {"site"}

# 这些指标由单元测试断言过（internal/collector/staleage_test.go），
# 但在「还没发生过对应事件」的采集机上不会有序列，因此不在 /metrics 里。
UNIT_VERIFIED = {
    "miwifi_exporter_endpoint_stale_age_seconds": {"host", "endpoint"},
    "miwifi_exporter_last_success_age_seconds": {"host"},
    "miwifi_exporter_breaker_transitions_total": {"host", "from", "to"},
}


def parse_metrics(text):
    """从 exposition 文本里抽出指标名与 label 名。"""
    names, labels = set(), set()
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        head = line.split("{", 1)
        names.add(head[0].split(" ")[0])
        if len(head) > 1:
            body = head[1].split("}", 1)[0]
            for part in body.split(","):
                if "=" in part:
                    labels.add(part.split("=", 1)[0].strip())
    return names, labels


def parse_schema_line(line):
    """解析黄金文件的一行："metric{label1,label2}" 或 "metric"。"""
    if "{" not in line:
        return line.split(" ")[0], set()
    name, body = line.split("{", 1)
    body = body.split("}", 1)[0]
    # 黄金文件里的 label 写成**纯名字**（没有 =value），
    # 例如 miwifi_exporter_scrape_total{host,mode,result}。
    labels = set()
    for p in body.split(","):
        p = p.strip()
        if not p:
            continue
        labels.add(p.split("=", 1)[0].strip())
    return name.split(" ")[0], labels


# urllib 在 macOS 上会读**系统代理设置**（getproxies_macosx_sysconf），
# 而 curl 不会。开着 Clash/Surge 之类的代理时，urllib 会被代理劫走，
# 访问本机 port-forward 直接返回 404 —— 跟 Prometheus 一点关系没有，
# 但报错看着像 Prometheus 挂了，很容易误判。
# 所以这里显式用空 ProxyHandler 绕开代理。
_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def fetch(url):
    with _OPENER.open(url, timeout=15) as r:
        return r.read().decode("utf-8", "replace")


def strip_expr(expr):
    """剥掉选择器内容、by()/without() 的 label 列表、字符串字面量。"""
    e = re.sub(r"\{[^}]*\}", " ", expr)
    e = re.sub(r"\b(by|without|on|ignoring|group_left|group_right)\s*\([^)]*\)", " ", e)
    e = re.sub(r'"[^"]*"', " ", e)
    return e


def check_expr(expr, real_metrics, real_labels, where, problems):
    for m in re.findall(r"\b(miwifi_[a-zA-Z0-9_]*|ikuai_[a-zA-Z0-9_]*)\b", strip_expr(expr)):
        if m in real_metrics or m in UNIT_VERIFIED:
            continue
        problems.append((where, "指标 " + m))
    for sel in re.findall(r"\{([^}]*)\}", expr):
        for part in sel.split(","):
            if "=" not in part:
                continue
            # 标签名后面可能跟着匹配运算符（!= / =~ / = / !=），要剥掉。
            label = re.split(r"[=!~]", part.split("=", 1)[0], 1)[0].strip()
            if (label in PROMETHEUS_BUILTIN_LABELS or label in real_labels
                    or label in TARGET_LABELS):
                continue
            problems.append((where, "label " + label))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--metrics", action="append", default=[], help="本地 /metrics 文件（可多次）")
    ap.add_argument("--fetch", action="append", default=[], help="host:port（可多次），从 http://host:port/metrics 拉")
    ap.add_argument("--schema", action="store_true",
                    help="同时用仓库里的黄金文件 deploy/testdata/metrics-schema.txt 作基准（CI 用）")
    args = ap.parse_args()

    if not args.metrics and not args.fetch and not args.schema:
        ap.error("至少给一个 --metrics 文件 / --fetch 地址 / --schema")

    texts = []
    for path in args.metrics:
        with open(path, encoding="utf-8") as f:
            texts.append(f.read())
    for target in args.fetch:
        texts.append(fetch("http://%s/metrics" % target))

    real_metrics, real_labels = set(), set()
    for t in texts:
        n, l = parse_metrics(t)
        real_metrics |= n
        real_labels |= l

    if args.schema:
        schema_path = os.path.join(REPO, "deploy", "testdata", "metrics-schema.txt")
        with open(schema_path, encoding="utf-8") as f:
            for line in f:
                line = line.strip()
                if not line or line.startswith("#"):
                    continue
                n, l = parse_schema_line(line)
                real_metrics |= {n}
                real_labels |= l

    problems = []
    checked = 0

    # 告警规则（Prometheus 原生 rule_files 形态）
    rules_path = os.path.join(REPO, "deploy", "prometheus", "miwifi-alerts.yaml")
    with open(rules_path, encoding="utf-8") as f:
        rules = yaml.safe_load(f)
    for g in rules["groups"]:
        for r in g["rules"]:
            checked += 1
            check_expr(r["expr"], real_metrics, real_labels, "alert " + r["alert"], problems)

    # dashboard
    for name in ("miwifi-dashboard.json", "home-network-dashboard.json"):
        path = os.path.join(REPO, "deploy", "grafana", name)
        with open(path, encoding="utf-8") as f:
            dash = json.load(f)
        for p in dash.get("panels", []):
            for t in p.get("targets", []):
                expr = t.get("expr", "")
                if not expr:
                    continue
                checked += 1
                where = "%s panel %s「%s」" % (name, p.get("id"), p.get("title"))
                check_expr(expr, real_metrics, real_labels, where, problems)

    print("检查了 %d 处指标/label 引用（基准：%d 个指标名 / %d 个 label 名）"
          % (checked, len(real_metrics), len(real_labels)))
    if problems:
        print("")
        print("!! 以下引用在真实 /metrics 里不存在：")
        for where, what in problems:
            print("   %s -> %s" % (where, what))
        return 1
    print("全部命中 ✓")
    return 0


if __name__ == "__main__":
    sys.exit(main())
