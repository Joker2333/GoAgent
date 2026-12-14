#!/usr/bin/env python3
"""Analyze existing deterministic stress evidence; no execution or result edits."""
from pathlib import Path
import json

ROOT = Path('/home/ubuntu/go-agent-sdk/test-results/v07-20261207/matrix')
OLD = Path('/home/ubuntu/go-agent-sdk/test-results/context-v06-20261207/matrix/manifest.json')


def load(path):
    return json.loads(path.read_text())


def workload(command):
    result = []
    skip = False
    for arg in command[1:]:
        if skip:
            skip = False
        elif arg in ['-out', '-cpuprofile']:
            skip = True
        else:
            result.append(arg)
    return result


def main():
    manifest = load(ROOT / 'manifest.json')
    old = {x['name']: x for x in load(OLD)['cases']}
    rows = []
    incomplete = []
    for item in manifest['cases']:
        name = item['name']
        p = ROOT / name
        if not (p / 'execution.json').exists() or not (p / 'result.json').exists():
            incomplete.append(name)
            continue
        d, execution = load(p / 'result.json'), load(p / 'execution.json')
        row = {'name': name, 'workload_flags_unchanged': workload(item['command']) == workload(old[name]['command']),
               'returncode': execution['returncode'], 'wall_seconds': execution['wall_seconds'],
               'sampled_peak_rss_mib': execution['sampled_peak_rss_kib'] / 1024,
               'sampling_note': 'sampled peak only; short workloads may finish between samples',
               'error_details': d.get('errors', [])}
        if 'success' in d:
            row.update({'kind': 'concurrency', 'task_completed': d['success'],
                        'correctness': d.get('correctness'), 'counts': d['counts'],
                        'latency_ms': {k.replace('_ns', '_ms'): v / 1e6 for k, v in d['latency'].items()},
                        'throughput': d['throughput'], 'concurrency': d['concurrency'],
                        'sqlite': d.get('sqlite'), 'expected_safety_pause': False,
                        'regression_expectation_met': execution['returncode'] == 0 and d['success']})
        else:
            checks, final = d['checks'], d['final']
            pause = name == 'context-default-limit8'
            expected = (pause and execution['returncode'] == 1 and not d['pass']
                        and 'summary request limit reached' in d['observed_stop']
                        and final['compact_committed'] == 8
                        and d['completed_turns'] == 10
                        and final['unknown_operations'] == 0
                        and final['unsettled_requests'] == 0
                        and checks['window_admission']
                        and checks['local_and_ancestor_budget_consistency']
                        and checks['payload_exact_once_and_immutable']
                        and checks['recent_suffix_raw']
                        and checks['summary_not_canonical'])
            row.update({'kind': 'context', 'task_completed': d['pass'], 'expected_safety_pause': pause,
                        'regression_expectation_met': bool(expected) if pause else execution['returncode'] == 0 and d['pass'] and all(checks.values()),
                        'observed_stop': d['observed_stop'], 'completed_turns': d['completed_turns'],
                        'elapsed_ms': d['elapsed_ms'], 'checks': checks, 'final': final,
                        'sqlite_reopen_equal': d['sqlite_reopen_equal'],
                        'distributions': d.get('distributions', {}),
                        'read_quality_note': 'deterministic summary fixture, not semantic equivalence or real-model quality'})
            if pause:
                row['pause_note'] = 'Not task success. Parent join remains waiting; completion/group-finish checks are false because child is suspended. No automatic resume or replay.'
        rows.append(row)
    result = {'schema_version': 1, 'cases': rows, 'incomplete': incomplete,
              'total': len(manifest['cases']), 'task_completed': sum(x['task_completed'] for x in rows),
              'expected_safety_pauses': sum(x['expected_safety_pause'] and x['regression_expectation_met'] for x in rows),
              'expectations_met': sum(x['regression_expectation_met'] for x in rows),
              'all_flags_unchanged': all(x['workload_flags_unchanged'] for x in rows),
              'notes': manifest['notes'] + ['Pressure binaries correspond to the first code freeze; the later SQLite cancellation cleanup patch is separately retested. These measurements are not the final binary performance of that patch.', 'Runs overlap tests and real network work; latency differences must not be described as a controlled speedup.']}
    (ROOT / 'analysis.json').write_text(json.dumps(result, ensure_ascii=False, indent=2) + '\n')
    lines = ['# v0.7 七项离线兼容回归', '', '|负载|任务完成|预期安全暂停|负载预期满足|墙钟秒|采样峰值MiB|', '|---|---|---|---|---:|---:|']
    for r in rows:
        lines.append(f"|{r['name']}|{r['task_completed']}|{r['expected_safety_pause']}|{r['regression_expectation_met']}|{r['wall_seconds']:.2f}|{r['sampled_peak_rss_mib']:.1f}|")
    lines += ['', f"完成{result['task_completed']}/{result['total']}，符合预期的安全暂停{result['expected_safety_pauses']}，未完成采集{len(incomplete)}。", '', '这是原负载参数兼容回归，不是本轮真实模型成功率，不把limit8暂停记为完成。所有结果保留原始退出码和未通过的完成检查。资源值是采样峰值，不是严格内存上限。', '', '本轮与其他测试重叠，不作受控性能增速比较。第一轮冻结二进制与最终SQLite取消收尾修复的关系，见主验收报告。']
    (ROOT / 'REPORT.md').write_text('\n'.join(lines) + '\n')
    print(json.dumps({k: v for k, v in result.items() if k not in ['cases', 'notes']}, ensure_ascii=False))


if __name__ == '__main__':
    main()
