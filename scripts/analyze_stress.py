#!/usr/bin/env python3
"""Summarize only completed stress evidence; generate CSV/JSON and real-data plots."""
import argparse
import csv
import json
from pathlib import Path


def mib(value):
    return value / (1024 * 1024)


def summarize(directory):
    execution = json.loads((directory / 'execution.json').read_text())
    path = directory / 'result.json'
    row = {'case': directory.name, 'returncode': execution['returncode'],
           'termination': execution['termination_reason'],
           'process_wall_s': execution['wall_seconds'],
           'external_peak_rss_mib': execution['sampled_peak_rss_kib']/1024,
           'external_cpu_s': execution['sampled_cpu_seconds']}
    if not path.exists():
        row.update({'kind': 'missing_result', 'pass': False})
        return row, {}
    d = json.loads(path.read_text())
    if 'parameters' in d:
        p = d['parameters']; latency = d['latency']; counts = d['counts']
        row.update({'kind': 'concurrency', 'store': p['store'], 'concurrency': p['concurrency'],
                    'tasks': p['tasks'], 'children': p['children'], 'turns': p['turns'],
                    'payload_bytes': p['tool_bytes'], 'pass': d['success'],
                    'completed': counts['completed'], 'model_calls': counts['model_calls'],
                    'tool_calls': counts['payload_tool_calls'],
                    'workload_s': p['release_to_all_boundaries_ns']/1e9,
                    'throughput_tasks_s': d['throughput']['completed_per_second'],
                    'p50_s': latency['p50_ns']/1e9, 'p95_s': latency['p95_ns']/1e9,
                    'p99_s': latency['p99_ns']/1e9,
                    'model_max_active': d['concurrency']['model_max_active'],
                    'total_alloc_gib': d['memory']['total_allocated_bytes']/(1024**3),
                    'gc_cycles': d['memory']['gc_cycles'],
                    'goroutines_before': d['memory']['goroutines_before'],
                    'goroutines_after': d['memory']['goroutines_after'],
                    'load_calls': d['store']['load_calls'], 'update_calls': d['store']['update_calls'],
                    'boundary_load_calls': d['store'].get('boundary_load_calls'),
                    'legacy_observer': p.get('legacy_observer'),
                    'load_mean_ms': d['store']['load_mean_ns']/1e6,
                    'update_mean_ms': d['store']['update_mean_ns']/1e6,
                    'sqlite_reopen_equal': bool(d.get('sqlite',{}).get('reopened_load_ok')) if p['store']=='sqlite' else None,
                    'errors': json.dumps(d.get('correctness',{}).get('details',[]),ensure_ascii=False)})
    else:
        p=d['options']; f=d['final']; distributions=d['distributions']; resources=d['resources']
        steps=distributions.get('child.main.step_interval_ms',{})
        compact=distributions.get('compact.end_to_end_latency_ms',{})
        receipt_groups={}
        for receipt in d.get('payload_receipts',[]):
            receipt_groups.setdefault(receipt['turn'],set()).add(receipt['sibling'])
        observed_turns=0
        while len(receipt_groups.get(observed_turns+1,set()))==p['siblings']:
            observed_turns+=1
        row.update({'kind': 'context', 'store': p['store'], 'mode': p['mode'],
                    'turns': d['completed_turns'], 'siblings': p['siblings'],
                    'observed_complete_payload_turns': observed_turns,
                    'turns_note': 'turns is final-result counter; observed_complete_payload_turns is from receipts, not a completed Run claim',
                    'payload_bytes': p['payload_bytes'], 'pass': d['pass'],
                    'observed_stop':d.get('observed_stop'), 'workload_s': d['child_elapsed_ms']/1000,
                    'completed': sum(x['state']=='completed' for x in d.get('run_outcomes',[])),
                    'model_calls': f['requests'], 'tool_calls': f['payload_operations'],
                    'compact_committed': f['compact_committed'], 'compact_failed': f['compact_failed'],
                    'artifacts': f['artifacts'], 'state_mib': mib(f['state_json_bytes']),
                    'canonical_history_mib': mib(f['canonical_run_history_json_bytes']),
                    'state_history_ratio': f['state_json_bytes']/max(1,f['canonical_run_history_json_bytes']),
                    'main_input_tokens_max': distributions.get('child.main.input_tokens',{}).get('max'),
                    'main_window': p['window'],
                    'step_p50_s': steps.get('median',0)/1000,
                    'step_p95_s': steps.get('p95',0)/1000,
                    'step_first_quarter_s': steps.get('first_quarter_mean',0)/1000,
                    'step_last_quarter_s': steps.get('last_quarter_mean',0)/1000,
                    'step_last_first_ratio': steps.get('last_first_ratio'),
                    'compact_p50_s': compact.get('median',0)/1000,
                    'compact_p95_s': compact.get('p95',0)/1000,
                    'unknown_operations': f['unknown_operations'],
                    'unsettled_requests': f['unsettled_requests'],
                    'sqlite_reopen_equal': d['sqlite_reopen_equal'] if p['store']=='sqlite' else None,
                    'resource_heap_peak_mib': max((mib(x['heap_alloc_bytes']) for x in resources), default=0),
                    'resource_rss_peak_mib': max((mib(max(0,x['rss_bytes'])) for x in resources), default=0),
                    'total_alloc_gib': (resources[-1]['total_alloc_bytes']-resources[0]['total_alloc_bytes'])/(1024**3) if resources else 0,
                    'gc_cycles': resources[-1]['gc_count']-resources[0]['gc_count'] if resources else 0,
                    'errors': json.dumps(d.get('errors',[]),ensure_ascii=False)})
        if directory.name=='context-default-limit8':
            row['expected_safety_boundary_observed']= (f['compact_committed']==8 and 'summary request limit reached' in d.get('observed_stop',''))
    return row,d


def plots(output, rows, documents):
    import matplotlib
    matplotlib.use('Agg')
    import matplotlib.pyplot as plt
    plt.style.use('seaborn-v0_8-whitegrid')
    plt.rcParams.update({'font.family':'Noto Sans CJK SC','axes.unicode_minus':False,'font.size':10})
    colors=['#206a8a','#b96632','#56804b']
    fig, axes=plt.subplots(2,2,figsize=(11,7), constrained_layout=True)
    for col,store in enumerate(['memory','sqlite']):
        rs=sorted([r for r in rows if r.get('kind')=='concurrency' and r.get('store')==store and r['case'].startswith(store+'-c') and r.get('pass')],key=lambda r:r['concurrency'])
        for ax,field,label in [(axes[0,col],'throughput_tasks_s','完成任务 / 秒'),(axes[1,col],'p95_s','任务 P95 / 秒')]:
            if rs:
                xs=[r['concurrency'] for r in rs]; ys=[r[field] for r in rs]
                ax.plot(xs,ys,'o-',color=colors[col],lw=2)
                for x,y in zip(xs,ys): ax.annotate(f'{y:.2f}',(x,y),xytext=(0,7),textcoords='offset points',ha='center',fontsize=9)
                ax.set_xticks(xs); ax.set_ylim(bottom=0)
            ax.set_ylabel(label); ax.set_xlabel('配置的并发根任务数')
        axes[0,col].set_title(f'{store}：每组 {rs[0]["tasks"] if rs else "?"} 个任务，4 次工具调用 / 任务')
    fig.suptitle('并发阶梯：同一 Engine / Store，离线模型，1 KiB 工具结果\n不同 Store 的总任务数不同，不作跨 Store 容量排名',fontsize=13)
    fig.savefig(output/'concurrency.png',dpi=170); plt.close(fig)
    name='context-memory-10min'; d=documents.get(name)
    if d:
        calls=[x for x in d['model_calls'] if x['model']=='child' and x['purpose']=='main']
        resources=d['resources']; growth=[x for x in d['growth'] if x['state_bytes_measured']]
        fig,axs=plt.subplots(2,2,figsize=(11,7),constrained_layout=True)
        ax=axs[0,0]; ax.plot([x['at_ms']/60000 for x in calls],[x['estimated_input_tokens'] for x in calls],color=colors[0]); ax.axhline(d['options']['window'],ls='--',c='#9b3c3c',label='主模型窗口'); ax.set_ylabel('主请求估算输入 tokens'); ax.legend()
        ax=axs[0,1]; ax.plot([x['at_ms']/60000 for x in growth],[mib(x['state_json_bytes']) for x in growth],label='完整 State',c=colors[0]); ax.plot([x['at_ms']/60000 for x in growth],[mib(x['canonical_run_history_json_bytes']) for x in growth],label='原始 Run 历史',c=colors[1]); ax.set_ylabel('序列化数据 / MiB'); ax.legend()
        ax=axs[1,0]; ax.plot([x['at_ms']/60000 for x in resources],[mib(max(0,x['rss_bytes'])) for x in resources],label='RSS',c=colors[0]); ax.plot([x['at_ms']/60000 for x in resources],[mib(x['heap_alloc_bytes']) for x in resources],label='Go HeapAlloc',c=colors[1],alpha=.7); ax.set_ylabel('进程资源 / MiB'); ax.legend()
        ax=axs[1,1]; sc=[x for x in calls if x.get('same_run_main_entry_interval_ms',0)>0]; ax.plot([x['at_ms']/60000 for x in sc],[x['same_run_main_entry_interval_ms']/1000 for x in sc],c=colors[0],lw=1); ax.axhline(d['options']['step_delay_ns']/1e9,ls='--',c=colors[1],label='每轮模拟推理延迟'); ax.set_ylabel('相邻主模型入口间隔 / 秒'); ax.legend()
        for ax in axs.flat: ax.set_xlabel('同一持续任务的运行时间 / 分钟')
        fig.suptitle(f'持续上下文压缩：{d["completed_turns"]} 轮，{d["final"]["compact_committed"]} 次已提交摘要\n离线确定性摘要；原始账本保留，RSS 增长不等于已证明内存泄漏',fontsize=13)
        fig.savefig(output/'context-longrun.png',dpi=170);plt.close(fig)
    base=[r for r in rows if r['case'] in ['context-memory-semantic-64','context-memory-micro-64','context-memory-disabled-64']]
    if len(base)==3:
        fig,axs=plt.subplots(1,3,figsize=(12,4),constrained_layout=True)
        for ax,field,label in zip(axs,['workload_s','state_mib','step_p95_s'],['Child 完整任务 / 秒','最终完整 State / MiB','相邻主模型入口 P95 / 秒']):
            vals=[r[field] for r in base];ax.bar([r['mode'] for r in base],vals,color=colors);ax.set_ylabel(label);ax.set_ylim(0,max(vals)*1.22 if max(vals)>0 else 1)
            for i,v in enumerate(vals):ax.text(i,v,f'{v:.2f}',ha='center',va='bottom')
        fig.suptitle('64 轮压缩对照：2 个 4 KiB 工具结果 / 轮，零人为延迟\ndisabled 不实施模型窗口准入；此组仅比较本地执行成本，不评摘要质量',fontsize=12)
        fig.savefig(output/'context-comparison.png',dpi=170);plt.close(fig)


def main():
    p=argparse.ArgumentParser();p.add_argument('directory',type=Path);args=p.parse_args()
    rows=[];docs={}
    for directory in sorted(args.directory.iterdir()):
        if directory.is_dir() and (directory/'execution.json').exists():
            row,doc=summarize(directory);rows.append(row);docs[directory.name]=doc
    (args.directory/'analysis.json').write_text(json.dumps(rows,ensure_ascii=False,indent=2)+'\n')
    fields=list(dict.fromkeys(k for row in rows for k in row))
    with (args.directory/'summary.csv').open('w',newline='') as f:
        writer=csv.DictWriter(f,fieldnames=fields);writer.writeheader();writer.writerows(rows)
    plots(args.directory,rows,docs)
    print(json.dumps(rows,ensure_ascii=False,indent=2))


if __name__=='__main__':
    main()
