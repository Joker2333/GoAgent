#!/usr/bin/env python3
"""Plot measured v0.4/v0.6 data without the historical script's v0.3 label."""
import json
from pathlib import Path
import matplotlib
matplotlib.use('Agg')
import matplotlib.pyplot as plt

root = Path(__file__).resolve().parents[3]
old = {r['case']: r for r in json.loads((root/'test-results/optimization-v04-20261207/analysis.json').read_text())}
current = Path(__file__).resolve().parents[1]/'matrix'
new = {r['case']: r for r in json.loads((current/'analysis.json').read_text())}
plt.rcParams.update({'font.family':'Noto Sans CJK SC','axes.unicode_minus':False})
fig, axes = plt.subplots(1, 3, figsize=(13, 4), constrained_layout=True)
cases = ['context-memory-semantic-64', 'context-memory-micro-64', 'context-sqlite-semantic-40']
labels = ['Memory semantic 64轮', 'Memory micro+fallback 64轮', 'SQLite semantic 40轮']
for ax, field, title in zip(axes, ['workload_s','state_mib','step_p95_s'], ['完整child任务 / 秒','最终完整State / MiB','相邻main入口P95 / 秒']):
    for offset, data, version, color in [(-.19,old,'v0.4','#87674a'),(.19,new,'v0.6','#237a93')]:
        values=[data[n][field] for n in cases]
        xs=[i+offset for i in range(3)]
        ax.bar(xs,values,width=.38,label=version,color=color)
        for x,v in zip(xs,values):ax.text(x,v,f'{v:.2f}',ha='center',va='bottom',fontsize=9)
    ax.set_xticks(range(3),labels,rotation=17,ha='right',fontsize=8)
    ax.set_ylabel(title)
    ax.set_ylim(0,ax.get_ylim()[1]*1.16)
    ax.legend()
fig.suptitle('v0.6保真保护的真实成本：相同离线负载，每组单次\n并非全面性能优化；新增恢复提示、校验和canonical重建会增加开销',fontsize=12)
fig.savefig(current/'v04-v06-comparison.png',dpi=170)
plt.close(fig)
