"""Verify paid-action boundaries against the disposable workbench and a loopback fixture."""
import os
import sys
from importlib.metadata import version
from pathlib import Path
from time import monotonic

from playwright.sync_api import expect, sync_playwright

CONFIG = Path(os.environ['RELAYGAUGE_TEST_WORKSPACE'])
STATION = '指纹闭环验收'
PRIMARY = '首选组'
BACKUP = '备用组'
MODEL = 'gpt-4o'


started = monotonic()


def timing(step):
    print(f'指纹验收累计 {monotonic() - started:.2f}s · {step}')


def fits(page):
    assert page.evaluate('document.documentElement.scrollWidth <= window.innerWidth'), '独立检测页面横向溢出'


def navigate(page, name):
    button = page.locator(f'[data-page="{name}"]')
    if page.viewport_size['width'] <= 760:
        page.locator('#menu').click()
    button.click()


def primary_group(page):
    navigate(page, 'groups')
    group = page.locator('.history-group-entry').filter(has_text=STATION).filter(has_text=PRIMARY)
    expect(group).to_have_count(1)
    return group


def check_plan(page):
    expect(page.locator('#fp-plan input:checked')).to_have_count(1)
    expect(page.locator('#fp-plan')).to_contain_text(f'{STATION} · {PRIMARY} · {MODEL} · 目录内 · 特征库已收录')
    expect(page.locator('#fp-cost')).to_contain_text('最多 3 次额外请求')
    expect(page.locator('#fp-cost')).to_contain_text('影响选路')
    fits(page)


def history(page, target):
    query = {'model': MODEL, 'group_id': target['group_id']}
    response = page.request.get('/api/model-fingerprint/history', params=query)
    assert response.ok
    runs = response.json()['runs']
    assert all(all(run[k] == v for k, v in target.items()) for run in runs)
    return runs


def relay(page, key, expected):
    # A normal (non-CLI) request must respect avoidance but not initiate sampling.
    response = page.request.post('/v1/responses', headers={'Authorization': 'Bearer ' + key},
                                 data={'model': MODEL, 'input': 'route-check', 'stream': True}, max_redirects=0)
    assert response.ok and expected in response.text(), '中转未走预期渠道'


def submit_batch(page, button):
    # The hidden history keeps the previous batch's completed progress until showHistory runs.
    with page.expect_response(lambda r: r.url.endswith('/api/model-fingerprint/batches')
                              and r.request.method == 'POST') as submitted:
        page.locator(button).click()
    assert submitted.value.status == 202
    batch_id = submitted.value.json()['batch_id']
    expect(page.locator('#fp-history-title')).to_have_text(f'批次进度 · {batch_id}')


def wait_for_result(page, selector, text):
    # Scoring finishes asynchronously. Observe the next rendered result
    # without increasing the polling interval as a long assertion would.
    page.wait_for_function("""([selector, text]) =>
        document.querySelector(selector)?.textContent.includes(text)""",
        arg=[selector, text], timeout=45000)
    expect(page.locator(selector)).to_contain_text(text)
    timing("评分完成")


def submit_one(page, outcome):
    check_plan(page)
    submit_batch(page, '#fp-submit')
    wait_for_result(page, '#fp-progress', '已结束 1 / 1 轮 · 失败 0 轮')
    row = page.locator('#fp-runs .fp-run')
    expect(row).to_have_count(1)
    expect(row).to_contain_text(outcome)
    return row


def check_usage(container):
    expect(container).to_contain_text('请求 3 次 · 成功 3 次')
    expect(container).to_contain_text('估算费用合计：0.00198 USD')
    container.locator('.fp-result-sampling > summary').click()
    expect(container).to_contain_text('分组倍率：2')
    questions = container.locator('.preview-fingerprint-question')
    expect(questions).to_have_count(3)
    expect(questions).to_contain_text(['Token：输入 100 · 缓存 40 · 输出 50 · 总计 150'] * 3)
    expect(questions).to_contain_text(['估算费用：0.00066 USD'] * 3)


def check_work(page, target, work, cycle):
    find = page.locator
    primary_group(page).locator('.history-latest-open').click()
    summary = find('#preview-fingerprint-details > summary')
    summary.click()
    expect(find('#preview-fingerprint-group')).to_contain_text(PRIMARY)
    expect(find('#preview-fingerprint-model')).to_have_text(MODEL)
    expect(find('.preview-fingerprint-warning')).to_contain_text('最多 3 次额外请求')
    expect(find('.preview-fingerprint-warning')).to_contain_text('影响选路')
    choices = find('#preview-fingerprint-history button')
    start = find('#preview-fingerprint-start')
    expect(start).to_be_enabled()
    expect(choices).to_have_count(cycle)
    start.click()
    expect(choices).to_have_count(cycle + 1)
    wait_for_result(page, '#preview-fingerprint-history button:last-of-type', '首位 mimo-v2.6-pro')
    result = find('#preview-fingerprint-result')
    expect(result).to_contain_text('本轮结论：不匹配 · 已采纳')
    expect(result).to_contain_text('当时避让中')
    measured = result.locator('.fp-result-value').inner_text()
    assert measured.endswith('%')
    check_usage(result)
    assert find('#preview-dialog').evaluate('node => node.scrollWidth <= node.clientWidth')
    find('#preview-fingerprint-combination').click()
    expect(find('#fp-history-title')).to_contain_text(f'{STATION} · {PRIMARY} · {MODEL}')
    rows = find('#fp-runs .fp-run')
    expect(rows).to_have_count(4 * cycle + 2)
    expect(rows.first).to_contain_text('作品旁证')
    expect(rows.first.locator('.fp-run-percent')).to_have_text(measured)
    expect(rows.first.locator('.fp-run-percent')).to_be_visible()
    expect(rows.first.locator('.fp-run-leader')).to_contain_text('mimo-v2.6-pro')
    expect(rows.nth(1)).to_contain_text('手动')
    run = history(page, target)[0]
    assert run['source'] == 'work' and run['work_id'] == work
    rows.first.get_by_text(f'关联作品 #{work}', exact=True).click()
    summary.click()
    expect(choices).to_have_count(cycle + 1)
    expect(result).to_contain_text('当时避让中')
    find('#preview-fingerprint-combination').click()
    expect(rows).to_have_count(4 * cycle + 2)
    find('#fp-history-source').select_option('work')
    find('#fp-filter').click()
    expect(rows).to_have_count(cycle + 1)
    expect(rows.first).to_contain_text('作品旁证')
    return run['id'], measured


def check_origin(page, origin):
    expect(page.locator('#fp-history-title')).to_contain_text(f'截至 #{origin} 的历史')
    row = page.locator('#fp-runs .fp-run').first
    expect(row).to_have_attribute('data-run-id', str(origin))
    expect(row).to_contain_text('当时避让中')
    fits(page)


def check_avoidance(page, origin, measured):
    find = page.locator
    find('#fp-recovery').click()
    queue = find('#fp-targets .fp-queue-item[aria-pressed=true]')
    expect(queue).to_have_count(1)
    expect(queue).to_contain_text(PRIMARY)
    detail = find('#fp-detail > .fp-run')
    expect(detail.locator('.fp-run-percent')).to_be_visible()
    expect(detail.locator('.fp-run-percent')).to_have_text(measured)
    expect(detail).to_contain_text(f'避让依据 #{origin}')
    expect(detail).to_contain_text(f'避让证据 #{origin}')
    expect(detail).to_contain_text('需在模型路由中手动恢复')
    expect(find(f'#fp-timeline [data-run-id="{origin}"]')).to_contain_text('作品旁证')
    a, b = queue.bounding_box(), detail.bounding_box()
    if page.viewport_size['width'] <= 760:
        assert a['y'] + a['height'] <= b['y']
    else:
        assert a['x'] + a['width'] <= b['x']
    fits(page)
    detail.get_by_text('查看路由', exact=True).click()
    lines = find('#codex-relay-models .route-channel-line')
    primary = lines.filter(has_text=PRIMARY)
    expect(primary).to_contain_text('指纹：指纹异常，已关闭')
    expect(primary).to_contain_text('人工：过关')
    expect(lines.filter(has_text=BACKUP)).to_contain_text('当前首选')
    primary.get_by_text(f'指纹证据 #{origin}', exact=True).click()
    check_origin(page, origin)


def check_failed_latest(page, origin):
    # View a failed follow-up without running or persisting another paid round.
    url = '/api/model-fingerprint/policy'
    snapshot = page.request.get(url).json()
    target, = [t for t in snapshot['targets'] if t.get('last_run_id') == origin]
    assert target['avoiding'] and target['affecting_run_id'] == origin
    target.update(last_run_id=origin + 1, last_status='error', last_verdict='error',
                  last_source='manual', last_result={'requested_reason': 'error'})
    page.route('**' + url, lambda route: route.fulfill(json=snapshot), times=1)
    page.locator('#fp-auto').click()
    heading = page.get_by_text(f'{STATION} · {PRIMARY} · {MODEL}', exact=True)
    row = page.locator('#fp-targets > .fp-run').filter(has=heading)
    expect(row).to_have_count(1)
    expect(row.locator('.fp-status')).to_contain_text('避让中')
    latest = row.locator('.fp-latest')
    expect(latest).to_contain_text('失败')
    expect(latest).to_contain_text('未采纳')
    expect(latest).not_to_contain_text('%')
    expect(latest).not_to_contain_text('首位')
    fits(page)


def check_recovery(page, cycle, key):
    find = page.locator
    find('#fp-new').click()
    find('#fp-search').fill(PRIMARY)
    find('#fp-select').click()
    row = submit_one(page, '本轮结论：匹配 · 已采纳')
    expect(row).to_contain_text('当时避让中')
    find('#fp-recovery').click()
    detail = find('#fp-detail > .fp-run')
    expect(detail).to_contain_text('避让中')
    detail.get_by_text('立即复测', exact=True).click()
    row = submit_one(page, '本轮结论：匹配 · 已采纳')
    expect(row).to_contain_text('当时避让中')
    measured = row.locator('.fp-run-percent')
    expect(measured).to_be_visible()
    row.get_by_text('本轮明细', exact=True).click()
    expect(row.locator('.fp-result-value')).to_have_text(measured.inner_text())
    check_usage(row)
    fits(page)
    find('#fp-auto').click()
    expect(find('#fp-expense')).to_contain_text(f'今日指纹请求 {7 + 12 * (cycle + 1)} 次')
    expect(find('#fp-metrics').locator('strong').first).to_have_text('0')
    find('#fp-recovery').click()
    relay(page, key, 'fixture-second')
    detail.get_by_text('查看路由', exact=True).click()
    primary = find('#codex-relay-models .route-channel-line').filter(has_text=PRIMARY)
    restore = primary.get_by_role('button', name='手动恢复指纹异常')
    page.once('dialog', lambda dialog: dialog.accept())
    with page.expect_response('**/api/workbench/quality/restore') as restored:
        restore.click()
    assert restored.value.ok
    expect(restore).to_have_count(0)
    expect(primary).to_contain_text('当前首选')
    navigate(page, 'fingerprint')
    find('#fp-recovery').click()
    expect(find('#fp-matches')).to_contain_text('暂无符合条件的组合')
    expect(find('#fp-targets .fp-queue-item')).to_have_count(0)


def check_trace(page, origin, cycle):
    # Reopen the old evidence after recovery, not the newest successful run.
    find = page.locator
    find('#notification-bell').click()
    find('#notification-all').click()
    items = find('#notification-list .notification-item').filter(has_text=STATION)
    expect(items.filter(has_text='已人工解除避让')).to_have_count(cycle + 1)
    items.filter(has_text='已触发避让').first.click()
    expect(find('#fp-matches')).to_contain_text(f'已定位 {STATION} · {PRIMARY} · {MODEL}')
    expect(find('#fp-origin')).to_have_text(f'通知依据 #{origin}')
    find('#fp-origin').click()
    check_origin(page, origin)
    navigate(page, 'requests')
    find('#relay-requests tr').filter(has_text=BACKUP).first.locator('button[data-request-id]').click()
    dialog = find('#relay-request-dialog')
    for fact in ('原首选', PRIMARY, '实际渠道', BACKUP, '指纹：指纹异常，已关闭'):
        expect(dialog).to_contain_text(fact)
    dialog.get_by_text(f'指纹证据 #{origin}', exact=True).click()
    check_origin(page, origin)


def prepare_reviewed_work(page):
    stations = page.request.get('/api/state').json()['stations']
    station, = [s for s in stations if s['name'] == STATION]
    group, = [g for g in station['groups'] if g['name'] == PRIMARY]
    target = {'station_id': station['id'], 'group_id': group['id'], 'model': MODEL}
    work = page.request.post('/api/detection/runs', data=target)
    assert work.status == 202
    work_id, = work.json()['ids']
    page.wait_for_function("""async id => (await (await fetch('/api/state')).json()).runs
        .some(r => r.id === id && r.status === 'success')""", arg=work_id, timeout=30000)
    assert page.request.post(f'/api/runs/{work_id}/judgment', data={'judgment': 'pass'}).ok
    return target, work_id


def check_judgment(page, work_id):
    current = page.request.get('/api/workbench/review', params={'id': work_id}).json()['current']
    assert current['id'] == work_id and current['judgment'] == 'pass'


def check_flow(page, target, work_id):
    issued = page.request.post('/api/codex/key/issue', data={})
    assert issued.ok
    key = issued.json()['client_key']
    relay(page, key, 'fixture-first')
    for cycle, width in enumerate((1366, 390)):
        page.set_viewport_size({'width': width, 'height': 800})
        primary_group(page).locator('.history-group-fingerprint').click()
        submit_one(page, '连续异常 1 次')
        origin, measured = check_work(page, target, work_id, cycle)
        check_avoidance(page, origin, measured)
        check_failed_latest(page, origin)
        relay(page, key, 'fixture-second')
        check_recovery(page, cycle, key)
        relay(page, key, 'fixture-first')
        check_trace(page, origin, cycle)
        timing("跨入口追溯")
        runs = history(page, target)
        assert len(runs) == 4 * (cycle + 1)
        current = runs[:4][::-1]
        assert [r['source'] for r in current] == ['manual', 'work', 'manual', 'manual']
        assert [r['decision']['verdict'] for r in current] == ['mismatch', 'mismatch', 'match', 'match']
        assert [r['decision']['avoiding'] for r in current] == [False, True, True, True]
        for run in current:
            result = run['result']
            assert result['estimate_usd'] == '0.00198'
            assert [q['parsed'] for q in result['questions']] == [296, 311, 327]
            assert all(q['completed'] and q['sent'] and q['estimate_usd'] == '0.00066' for q in result['questions'])
        print(f'模型指纹跨入口 {width}px：分组、作品、独立复测、路由切换与恢复、通知和请求追溯通过')
    assert page.request.post('/api/codex/key/revoke', data={}).ok


def check_settings(page, fingerprint, pelican):
    find = page.locator
    for saved, enabled, expected in [('fp-saved', 'fp-enabled', fingerprint),
                                     ('auto-pelican-saved', 'auto-pelican-enabled', pelican)]:
        expect(find('#' + saved)).to_have_text('已开启' if expected else '已关闭')
        expect(find('#' + enabled)).to_be_checked(checked=expected)
    assert find('#detection-timeout-dialog').evaluate('node => node.scrollWidth <= node.clientWidth')


def restore_settings(page, fingerprint, pelican, *, groups=False):
    page.reload()
    navigate(page, 'groups' if groups else 'fingerprint')
    page.locator('#detection-timeout-open' if groups else '#fp-settings').click()
    check_settings(page, fingerprint, pelican)


def save_fingerprint(page, enabled):
    find = page.locator
    find('#fp-enabled').set_checked(enabled)
    find('#fp-save').click()
    expect(find('#fp-apply')).to_be_disabled()
    find('#fp-ack').check()
    with page.expect_response(lambda r: r.url.split('?')[0].endswith('/api/model-fingerprint/policy')
                              and r.request.method == 'POST') as saved:
        find('#fp-apply').click()
    assert saved.value.ok, f'保存指纹策略失败：HTTP {saved.value.status}'
    expect(find('#fp-saved')).to_have_text('已开启' if enabled else '已关闭')


def check_switches(page, work_id):
    find = page.locator
    find('#fp-settings').click()
    check_settings(page, False, False)
    find('#auto-pelican-enabled').check()
    find('#detection-timeout-save').click()
    check_settings(page, False, True)
    restore_settings(page, False, True, groups=True)
    find('#fp-enabled').check()
    find('#fp-save').click()
    expect(find('#fp-apply')).to_be_disabled()
    expect(find('#fp-approval-detail')).to_contain_text('开启自动指纹检测')
    fits(page)
    find('#fp-dismiss').click()
    expect(find('#fp-saved')).to_contain_text('已关闭')
    restore_settings(page, False, True)
    check_judgment(page, work_id)
    save_fingerprint(page, True)
    restore_settings(page, True, True)
    find('#auto-pelican-enabled').uncheck()
    find('#detection-timeout-save').click()
    check_settings(page, True, False)
    restore_settings(page, True, False)
    check_judgment(page, work_id)
    find('#detection-timeout-close').click()
    find('#fp-auto').click()
    expect(find('#fp-policy-title')).to_contain_text('已开启')
    expect(find('#fp-expense')).to_contain_text('今日指纹请求 7 次')


def login(browser, port):
    base = 'http://127.0.0.1:' + str(int(port)) + '/'
    page = browser.new_page(base_url=base, viewport={'width': 1366, 'height': 800})
    page.set_default_timeout(10000)
    page.route('**/*', lambda route: route.continue_() if route.request.url.startswith(base) else route.abort())
    find = page.locator
    page.goto(base)
    find('#password').fill((CONFIG / 'access-password').read_text().strip())
    find('#submit').click()
    find('[data-page="fingerprint"]').click()
    return page


with sync_playwright() as pw:
    browser = pw.chromium.launch(channel='chromium', headless=True, args=[
        '--no-proxy-server', '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1',
    ])
    page = login(browser, os.environ['RELAYGAUGE_TEST_PORT'])
    timing("工作台登录")
    find = page.locator
    expect(find('#fp-library')).to_contain_text('收录 89 个模型')
    find('#fp-search').fill('独立指纹验收')
    find('#fp-select').click()
    expect(find('#fp-plan input:checked')).to_have_count(1)
    find('#fp-plan .fp-outside input').check()
    find('#fp-rounds').select_option('3')
    expect(find('#fp-cost')).to_contain_text('最多 18 次')
    find('#fp-submit').click()
    expect(find('#fp-execute')).to_be_disabled()
    assert not page.request.get('/api/model-fingerprint/history').json()['runs']
    find('#fp-back').click()
    find('#fp-rounds').select_option('1')
    find('#fp-submit').click()
    expect(find('#fp-confirm-cost')).to_contain_text('最多 6 次')
    find('#fp-risk').check()
    submit_batch(page, '#fp-execute')
    fits(page)
    page.set_viewport_size({'width': 390, 'height': 800})
    page.reload()
    wait_for_result(page, '#fp-progress', '已结束 2 / 2 轮 · 失败 1 轮')
    expect(find('#fp-runs .fp-run')).to_have_count(2)
    fits(page)
    find('#fp-batch-actions button').filter(has_text='仅重测失败目标').click()
    expect(find('#fp-plan .fp-pair')).to_have_count(1)
    expect(find('#fp-plan')).to_contain_text('目录组')
    expect(find('#fp-cost')).to_contain_text('最多 3 次')
    submit_batch(page, '#fp-submit')
    wait_for_result(page, '#fp-progress', '已结束 1 / 1 轮 · 失败 0 轮')
    page.set_viewport_size({'width': 320, 'height': 800})
    expect(find('#fp-runs .fp-run-score').get_by_text('未收录', exact=True)).to_be_visible()
    find('#fp-runs').get_by_text('本轮明细', exact=True).click()
    expect(find('#fp-runs .fp-result-value')).to_have_text('未收录')
    complete = find('#fp-runs details').filter(has_text='完整候选排名').last
    complete.locator('summary').click()
    expect(complete.locator('p')).to_have_count(89)
    fits(page)
    find('#fp-runs button').filter(has_text='组合历史').first.click()
    expect(find('#fp-runs .fp-run')).to_have_count(2)
    find('#menu').click()
    find('[data-page="groups"]').click()
    row = find('.history-group-entry').filter(has_text='独立指纹验收').filter(has_text='目录组').first
    row.locator('.history-group-fingerprint').click()
    expect(find('#fp-plan input:checked')).to_have_count(1)
    expect(find('#fp-plan')).to_contain_text('目录组')
    fits(page)
    find('#fp-auto').click()
    expect(find('#fp-policy-title')).to_contain_text('已关闭')
    expect(find('#fp-expense')).to_contain_text('今日指纹请求 7 次')
    expect(find('#fp-metrics').locator('strong').first).to_have_text('0')
    peer = login(browser, sys.argv[1])
    target, work_id = prepare_reviewed_work(peer)
    check_judgment(page, work_id)
    check_switches(page, work_id)
    timing("独立批次及开关")
    # Reopening a page does not publish the first node's policy to the relay node.
    synced = peer.request.post('/api/workbench/sync-config', data={}, max_redirects=0)
    assert synced.ok, f'中转节点同步指纹策略失败：HTTP {synced.status}'
    fits(page)
    page.set_viewport_size({'width': 1366, 'height': 800})
    find('#fp-recovery').click()
    expect(find('#fp-target-title')).to_contain_text('异常排查')
    expect(find('#fp-targets .fp-queue-item')).to_have_count(0)
    page.close()
    # Keep the relay node's isolated browser session. The first action in
    # check_flow opens the groups page and reads the synchronized routes.
    page = peer
    find = page.locator
    check_flow(page, target, work_id)
    find('#fp-auto').click()
    find('#fp-settings').click()
    check_settings(page, True, False)
    save_fingerprint(page, False)
    restore_settings(page, False, False)
    check_judgment(page, work_id)
    assert len(page.request.get('/api/model-fingerprint/history').json()['runs']) == 11
    chromium_version = browser.version
    timing("策略复核")
    browser.close()
    print('独立模型指纹：工作台真实接口、模拟上游、费用确认、刷新进度、仅重测失败、窄屏及开关不回放通过')

print("browser_passed fingerprint", chromium_version, version("playwright"))
