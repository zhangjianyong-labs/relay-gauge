"""按原评论、工单清单和当前合并版本核对追加的历史复核记录。"""

from collections import Counter
from dataclasses import replace
from hashlib import sha256
import json
import re

import delivery_check as audit
from issue_check import Checklist, VerificationError, read_api


class CommentError(VerificationError):
    def __init__(self, detail):
        super().__init__(detail["reason"] + "。下一步：" + detail.get("next_step", audit.AUDIT_STEPS["comment"]))
        self.problem = detail


def problem(issue, notes, ident, *, correction=False):
    note = next(row for row in notes if row["id"] == ident)
    raw = note.get("body") or ""
    visible = audit.RenderedComment(note["body_html"], issue.repository).text
    text = raw if isinstance(raw, str) and audit.has_unresolved(raw) else visible
    offset, reason = next(audit.unresolved_problems(text), (0, "证据歧义"))
    number = 1 + text.count("\n", 0, offset)
    match = audit.COMMENT_LABEL.match(text.split("\n")[number - 1])
    field = match[1] if match else "评论正文"
    prefix = "交付后有否定或待办" if correction else "现有评论含否定或待办"
    return dict(source="comment", issue=issue.number, comment_id=ident, line=number, field=field,
                reason=f"#{issue.number} {prefix}（评论 {ident} 第 {number} 行 {field}），{reason}",
                next_step="核实当前失败或异议，历史记录用 --review-comment 指定工单和评论并逐项核实")


def failure(number, ident, reason, *, field="历史复核"):
    return CommentError(dict(source="comment", issue=number, comment_id=ident, field=field,
                             reason=f"#{number} 评论 {ident} {field}：{reason}",
                             next_step="回读原评论及更正，重新核实版本、清单和逐项实测结果后预览"))


class AllItems(Checklist):
    """复用清单解析，勾选前后保持原顺序和项目文本。"""

    def handle_starttag(self, tag, attrs):
        super().handle_starttag(tag, [(k, v) for k, v in attrs if k != "checked"])


def digest(value):
    return sha256(json.dumps(value, ensure_ascii=False, sort_keys=True).encode()).hexdigest()


# 只处理指明位置的历史事实。逐一检查其余文字，不能把同段的另一个失败或异议一起消掉。
BUSINESS = re.compile(
    r"^(?:交付|改动|改动摘要|变更)[：:][^。；\n]*?终态(?:历史)?补读(失败)(?:时|会)(?:清除|清空|显示|禁用|不再使用)", re.M)
HISTORICAL = re.compile(
    r"^(?:历史|历史异常及处理结果)[：:]\s*(?:首轮|首次|第一轮)(?:测试|回归|检查|验收)(失败)(?=[。，；]|$)", re.M)
OLD_PR = re.compile(r"PR\s*#([1-9][0-9]{0,15})\s*(?:当时|当前)?(?:开放)?(待验收)(?=[。，；]|$)")
OLD_CLOSURE = re.compile(r"待 PR 合入 \x60?reg\x60? 且实际合并提交 CI 通过后关闭子工单。?$")
HEADER = "历史复核："
ITEM = "复核清单第"


def old_pull(issue, ident, number):
    pull = read_api(f"{audit.ROOT}/pulls/{number}")
    body = audit.VisibleBody(pull.get("body_html"), issue.repository).text
    if (pull.get("number") != number or pull.get("state") != "closed"
            or pull.get("base", {}).get("repo", {}).get("full_name") != issue.repository
            or pull.get("head", {}).get("repo", {}).get("full_name") != issue.repository
            or not audit.sha(pull.get("head", {}).get("sha"))
            or pull.get("base", {}).get("ref") not in ("reg", "main")
            or not re.search(rf"(?im)^\s*refs?\s+#{issue.number}\s*$", body)):
        raise failure(issue.number, ident, "原 PR 未关闭或无法核实同仓工单声明")
    return [number, body, pull["head"]["sha"], pull["base"]["ref"], pull.get("merge_commit_sha"), pull.get("merged_at")]


def template(issue, notes, commits, merge, ident):
    """从同一批已核实的远端资料重建。旧记录仅定位问题，验收证据由新记录独立提供。"""
    if not audit.positive(ident):
        raise failure(issue.number, None, "须指定有效评论编号")
    audit.review_comments(issue, notes, commits, reviewing=ident)
    note = next(row for row in notes if row["id"] == ident)
    actor = (note.get("user") or {}).get("login")
    text = note.get("body")
    rendered = audit.RenderedComment(note["body_html"], issue.repository, historical=True)
    rendered.render_difference = rendered.compare(text, commits, False)
    if rendered.render_difference:
        raise CommentError(audit.render_problem(issue.number, ident, rendered))
    if not actor or not note.get("updated_at") or not audit.sha(merge):
        raise failure(issue.number, ident, "评论作者、更新时间或验收版本缺失")
    matches = [(kind, match) for kind, pattern in (
        ("终态补读异常处理", BUSINESS), ("历史修复及复测", HISTORICAL), ("原任务由本次交付承接", OLD_PR))
               for match in pattern.finditer(text)]
    if len(matches) != 1:
        raise failure(issue.number, ident, "无法唯一识别业务描述、历史故障或原 PR 的验收事项")
    kind, match = matches[0]
    remaining = text[:match.start()] + text[match.end():]
    if match.re is OLD_PR:
        remaining = OLD_CLOSURE.sub("", remaining)
    if (any(not match.start(match.lastindex) <= offset < match.end(match.lastindex)
            for offset, _ in audit.unresolved_problems(text))
            or re.search(r"异议|反对|不同意|更正|存疑|暂缓|未修复|仍有|可能|预期|假设", text)
            or "待" in remaining
            or match.re is BUSINESS and any(n != str(issue.number) for n in re.findall(r"#(\d+)", match[0]))):
        raise failure(issue.number, ident, "另有否定、待办或歧义，不能按历史记录处理")
    prior = old_pull(issue, ident, int(match[1])) if match.re is OLD_PR else None
    checklist = AllItems()
    checklist.feed(issue.body_html)
    checklist.close()
    labels = [" ".join("".join(parts).split()) for parts in checklist.missing]
    if not labels or not all(labels) or len(labels) != issue.checked + len(issue.missing):
        raise failure(issue.number, ident, "无法逐项核对工单验收范围")
    scope = audit.VisibleBody(issue.body_html, issue.repository).text
    source = digest([issue.repository, issue.number, ident, actor, note["author_association"],
                     note["updated_at"], text, scope, prior])
    return dict(issue=issue.number, id=ident, merge=merge, source=source, kind=kind,
                pr=prior[0] if prior else None, manual=bool(audit.MANUAL.search(text)),
                items=[dict(original=label, verification="") for label in labels])


GENERIC = re.compile(r"相关|该项|指定|所有|全部|隔离|正式|当前|本次|功能|对应|目标|项目|原有|用例|场景|测试|回归|检查|验收|实测|复验|验证")


def terms(text):
    # 只用原文中可对照的对象，去掉通用验收词和标点，不推断同义词。
    text = GENERIC.sub(" ", text.casefold())
    return set(re.findall(r"[a-z][a-z0-9_]+", text) + re.findall(r"(?=([一-鿿]{2}))", text))


def objects(items):
    scopes = [terms(item["original"]) for item in items]
    counts = Counter(token for scope in scopes for token in scope)
    return [{token for token in scope if counts[token] == 1} or scope for scope in scopes]


def statements(number, review, merge):
    """逐项要求独立实测结果，禁止以旧 PR 关闭或整组 CI 代替。"""
    ident = review["id"]
    if (not audit.positive(ident) or number != review["issue"] or merge != review["merge"]
            or not review["items"] or not isinstance(review["items"], list)):
        raise failure(number, ident if audit.positive(ident) else None, "缺少逐项依据或工单、版本不符")
    prior = f"原 PR #{review['pr']}，" if review["pr"] else ""
    lines = [f"{HEADER}工单 #{number}，评论 {ident}，{prior}{review['kind']}，验收版本 {merge}，依据 {digest(review)}。"]
    seen = set()
    scopes = objects(review["items"])
    for index, item in enumerate(review["items"], 1):
        result = item["verification"]
        match = isinstance(result, str) and re.fullmatch(
            r"([\w /._#-]{2,80}?)(已修复并复测|回归测试|测试|回归|检查|实测|复验|验收)通过。?", result)
        subject = match[1].strip() if match else ""
        tokens = terms(subject)
        scope = scopes[index - 1]
        if (not match or not tokens or not result.isprintable() or audit.has_unresolved(result)
                or (scope or len(scopes) > 1) and tokens.isdisjoint(scope)
                or re.search(r"改动|希望|要求|计划|应当|预期|预计|期望|预估|假定|假设|争取|还需|才能|通过|成功"
                             r"|存疑|异议|待|未|失败|仍|可能|有望|大概|应该|PR|CI", subject, re.I)
                or not audit.verified_result(result.replace("复测通过", "复验通过"))
                or tokens in seen
                or review["kind"] == "历史修复及复测" and match[2] != "已修复并复测"):
            raise failure(number, ident, "须单独说明实测对象和通过结果，历史故障还须明确已修复并复测通过",
                          field=f"清单第 {index} 项")
        seen.add(frozenset(tokens))
        lines.append(f"{ITEM} {index} 项：{result}")
    if review["kind"] == "终态补读异常处理" and not any(
            {"终态", "补读", "缓存"} & tokens for tokens in seen):
        raise failure(number, ident, "缺少终态补读或缓存保护的实测依据")
    return lines


def has_statement(text):
    return any(line.startswith((HEADER, ITEM)) for line in text.splitlines())


def check_published(issue, prefix, record, merge, links, commits):
    """联合复核不读取本机计划。用远端旧评论和当前清单独立重建依据。"""
    record_id, body = record
    lines = [line for line in body.text.splitlines() if line.startswith((HEADER, ITEM))]
    match = re.match(rf"{HEADER}工单 #{issue.number}，评论 ([1-9][0-9]{{0,19}})，", lines[0])
    if not match or merge not in links:
        raise failure(issue.number, record_id, "复核声明或验收合并提交不符")
    review = template(replace(issue, comment_count=len(prefix)), prefix, commits, merge, int(match[1]))
    for item, line in zip(review["items"], lines[1:]):
        item["verification"] = line.partition("：")[2]
    if (lines != statements(issue.number, review, merge)
            or review["manual"] and not any(audit.manual_result(s, structured=False) for s in body.text.splitlines())):
        raise failure(issue.number, record_id, "复核依据、逐项结果或人工验收与远端不符")


def check_history(issue, notes, record, correction, merge, links, commits, *, joint=False):
    """只有指向唯一旧问题的可重建复核才能解除阻断。"""
    prefix = notes[:next(i for i, row in enumerate(notes) if row["id"] == record[0])] if record else []
    if correction is not None and not any(row["id"] == correction for row in prefix):
        raise CommentError(problem(issue, notes, correction, correction=joint))
    if record and has_statement(record[1].text):
        return check_published(issue, prefix, record, merge, links, commits)
    if correction is None:
        return
    if (record and issue.state == "closed" and issue.state_reason == "completed" and issue.complete
            and merge in links and not record[1].render_difference):
        # 兼容已关单的旧版主线承接记录。按同一套原文及 PR 校验，再核实独立的逐项覆盖说明。
        text = record[1].text
        evidence = next((line for line in text.splitlines() if line.startswith("验证：")
                         and audit.verified_result(line) and "覆盖" in line), "")
        covered = terms(evidence.partition("覆盖")[2])
        if covered and re.search(r"已纳入主线|已由本次主线交付承接", text):
            prior = template(replace(issue, comment_count=len(prefix)), prefix, commits, merge, correction)
            pr = prior["pr"]
            transferred = pr and re.search(rf"#{pr}\b[^。\n]*已由本次主线交付承接", text)
            business = prior["kind"] == "终态补读异常处理" and "补读" in covered
            if (not prior["manual"] and (transferred or business)
                    and all(scope & covered for scope in objects(prior["items"]))):
                return
    raise CommentError(problem(issue, notes, correction, correction=joint))
