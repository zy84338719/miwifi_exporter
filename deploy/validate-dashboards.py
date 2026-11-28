#!/usr/bin/env python3
"""校验 Grafana dashboard 的每条 PromQL 在真实 Prometheus 上**有没有数据**。

与 validate-promql.py 的分工：

  - validate-promql.py（离线）：校验指标名 / label 名**拼对没有**（CI 用，无 Prometheus 也能跑）；
  - 本脚本（在线）：校验查询**跑得通且出数**——指标名对了也可能一条都没数据
    （标签匹配错了、该 exporter 根本没这个指标、或者本来就是「当前为 0」的面板）。

用法：

    python3 deploy/validate-dashboards.py --prom http://127.0.0.1:9090

退出码：0 = 全部有数据；1 = 有面板无数据（需要人看）。
"""

import argparse
import json
import os
import re
import subprocess
import sys
import urllib.parse

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HERE)

# 面板里的模板变量及其默认值（与 dashboard JSON 里的 templating 一致）。
DEFAULT_VARS = {
    'miwifi-dashboard.json': {},
    'home-network-dashboard.json': {'site': 'home'},
}


def query(prom, expr):
    url = prom + '/api/v1/query?' + urllib.parse.urlencode({'query': expr})
    p = subprocess.run(['curl', '-s', '-m', '30', url], capture_output=True, text=True)
    if p.returncode != 0:
        return None, 'curl rc=%d' % p.returncode
    try:
        d = json.loads(p.stdout)
    except Exception:
        return None, '响应不是 JSON: %s' % p.stdout[:120]
    if d.get('status') != 'success':
        return None, d.get('error', 'unknown')
    return d['data']['result'], None


def metric_exists(prom, name):
    res, err = query(prom, name)
    if err:
        return False
    return len(res) > 0


def subst(expr, variables):
    for name, val in variables.items():
        expr = expr.replace('${' + name + '}', val).replace('$' + name, val)
    return expr


def metrics_in(expr):
    return set(re.findall(r'\b((?:miwifi|ikuai|process)_[a-zA-Z0-9_]*)\b', expr))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('--prom', default='http://127.0.0.1:9090', help='Prometheus 地址')
    ap.add_argument('--dashboard', action='append', default=[], help='只查指定 dashboard（文件名）')
    args = ap.parse_args()

    names = args.dashboard or list(DEFAULT_VARS)
    problems = []
    for name in names:
        path = os.path.join(REPO, 'deploy', 'grafana', name)
        d = json.load(open(path, encoding='utf-8'))
        variables = DEFAULT_VARS.get(name, {})
        print('=== %s（变量: %s）===' % (d.get('title'), variables or '无'))
        total = 0
        for p in d.get('panels', []):
            for t in p.get('targets', []):
                expr = t.get('expr', '')
                if not expr:
                    continue
                total += 1
                e = subst(expr, variables)
                res, err = query(args.prom, e)
                if err:
                    print('  ERROR  panel %s「%s」: %s' % (p.get('id'), p.get('title'), err))
                    problems.append((name, p.get('id'), p.get('title'), e, err))
                    continue
                if res:
                    continue
                # 空结果：区分「指标压根不存在」与「指标在但当前没数据」
                missing = [m for m in metrics_in(e) if not metric_exists(args.prom, m)]
                if missing:
                    print('  MISSING  panel %s「%s」: 指标不存在 %s' % (p.get('id'), p.get('title'), missing))
                    problems.append((name, p.get('id'), p.get('title'), e, 'missing metric'))
                else:
                    print('  EMPTY   panel %s「%s」: 指标在但当前无数据（若是「当前为 0」的面板，'
                          '表达式末尾需要 or vector(0)，否则面板显示 No data 而不是 0）'
                          % (p.get('id'), p.get('title')))
                    print('           %s' % e)
                    problems.append((name, p.get('id'), p.get('title'), e, 'empty'))
        print('  共 %d 条查询' % total)
        print()

    if problems:
        print('!! %d 条查询没有数据：' % len(problems))
        for name, pid, title, e, kind in problems:
            print('   [%s] panel %s「%s」(%s)' % (name, pid, title, kind))
            print('      %s' % e)
        return 1
    print('全部面板都有数据 ✓')
    return 0


if __name__ == '__main__':
    sys.exit(main())
