#!/usr/bin/env python3
"""Compare real stress analyses without converting failures to speedups.

Usage: python3 scripts/compare_stress.py BASELINE_DIR CURRENT_DIR
Both directories must contain analysis.json from analyze_stress.py.
"""
import argparse
import csv
import json
from pathlib import Path


def divide(a, b):
    if a is None or b is None or b == 0:
        return None
    return a / b


def compare(old, new):
    rows = []
    for name, n in new.items():
        o = old.get(name, {})
        both = bool(o.get('pass') and n.get('pass'))
        fixed = name != 'context-memory-10min'
        row = {
            'case': name,
            'baseline_pass': o.get('pass'),
            'current_pass': n.get('pass'),
            'baseline_workload_s': o.get('workload_s'),
            'current_workload_s': n.get('workload_s'),
            'fixed_workload_speedup': divide(o.get('workload_s'), n.get('workload_s')) if both and fixed else None,
            'baseline_throughput_tasks_s': o.get('throughput_tasks_s'),
            'current_throughput_tasks_s': n.get('throughput_tasks_s'),
            'baseline_p95_s': o.get('p95_s'),
            'current_p95_s': n.get('p95_s'),
            'baseline_observed_payload_turns': o.get('observed_complete_payload_turns'),
            'current_observed_payload_turns': n.get('observed_complete_payload_turns'),
            'baseline_tool_calls': o.get('tool_calls'),
            'current_tool_calls': n.get('tool_calls'),
            'baseline_total_alloc_gib': o.get('total_alloc_gib'),
            'current_total_alloc_gib': n.get('total_alloc_gib'),
            'baseline_alloc_gib_per_payload': divide(o.get('total_alloc_gib'), o.get('tool_calls')),
            'current_alloc_gib_per_payload': divide(n.get('total_alloc_gib'), n.get('tool_calls')),
            'baseline_gc_cycles': o.get('gc_cycles'),
            'current_gc_cycles': n.get('gc_cycles'),
            'baseline_state_mib': o.get('state_mib'),
            'current_state_mib': n.get('state_mib'),
            'baseline_first_step_s': o.get('step_first_quarter_s'),
            'current_first_step_s': n.get('step_first_quarter_s'),
            'baseline_last_step_s': o.get('step_last_quarter_s'),
            'current_last_step_s': n.get('step_last_quarter_s'),
            'baseline_external_peak_rss_mib': o.get('external_peak_rss_mib'),
            'current_external_peak_rss_mib': n.get('external_peak_rss_mib'),
            'baseline_load_calls': o.get('load_calls'),
            'current_load_calls': n.get('load_calls'),
            'baseline_update_calls': o.get('update_calls'),
            'current_update_calls': n.get('update_calls'),
            'note': 'No speedup for failed/incomplete baseline or variable-work 10min run; source measurements are single-run sandbox observations.'
        }
        rows.append(row)
    return rows


def plots(output, old, new):
    import matplotlib
    matplotlib.use('Agg')
    import matplotlib.pyplot as plt
    plt.style.use('seaborn-v0_8-whitegrid')
    plt.rcParams.update({'font.family': 'Noto Sans CJK SC', 'axes.unicode_minus': False, 'font.size': 10})
    fig, axes = plt.subplots(1, 3, figsize=(13, 4), constrained_layout=True)
    colors = ['#9b6a45', '#226f8a']
    for ax, store, counts in [(axes[0], 'memory', [1,8,32,64]), (axes[1], 'sqlite', [1,8,16])]:
        for data, label, color in [(old, '优化前 v0.3', colors[0]), (new, '本轮优化', colors[1])]:
            pairs = [(n, data.get(f'{store}-c{n:03d}')) for n in counts]
            pairs = [(n, r['throughput_tasks_s']) for n, r in pairs if r and r.get('pass') and r.get('throughput_tasks_s') is not None]
            if pairs:
                ax.plot([p[0] for p in pairs], [p[1] for p in pairs], 'o-', label=label, color=color)
        ax.set_title(f'{store} 并发吞吐')
        ax.set_xlabel('并发根任务数')
        ax.set_ylabel('完成任务 / 秒')
        ax.set_xticks(counts)
        ax.set_ylim(bottom=0)
        ax.legend()
    ax = axes[2]
    names = ['context-memory-semantic-64','context-memory-micro-64','context-memory-disabled-64']
    for data, label, color, offset in [(old, '优化前 v0.3', colors[0], -.18), (new, '本轮优化', colors[1], .18)]:
        pairs = [(i, data.get(name)) for i, name in enumerate(names)]
        pairs = [(i, r['workload_s']) for i, r in pairs if r and r.get('pass') and r.get('workload_s') is not None]
        if pairs:
            ax.bar([i+offset for i,_ in pairs], [v for _,v in pairs], width=.36, label=label, color=color)
    ax.set_xticks(range(3), ['semantic','micro + fallback','disabled'])
    ax.set_ylabel('同一 child 完成 64 轮 / 秒')
    ax.set_title('固定工作量的本地执行成本')
    ax.legend()
    fig.suptitle('相同离线负载的前后对照；每组单次，非生产 SLA\ndisabled 仅成本对照，不执行相同窗口准入；新观察器通过可选 Store 能力启用', fontsize=12)
    fig.savefig(output/'before-after.png', dpi=170)
    plt.close(fig)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('baseline', type=Path)
    p.add_argument('current', type=Path)
    args = p.parse_args()
    old = {x['case']: x for x in json.loads((args.baseline/'analysis.json').read_text())}
    new = {x['case']: x for x in json.loads((args.current/'analysis.json').read_text())}
    rows = compare(old, new)
    (args.current/'comparison.json').write_text(json.dumps(rows, ensure_ascii=False, indent=2)+'\n')
    with (args.current/'comparison.csv').open('w', newline='') as f:
        writer = csv.DictWriter(f, fieldnames=list(rows[0]) if rows else ['case'])
        writer.writeheader()
        writer.writerows(rows)
    plots(args.current, old, new)
    print(json.dumps(rows, ensure_ascii=False, indent=2))


if __name__ == '__main__':
    main()
