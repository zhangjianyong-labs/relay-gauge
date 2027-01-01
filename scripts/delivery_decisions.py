"""核对执行者逐项确认的正式替代决策；不从现状推断需求。"""

from datetime import datetime
import re

import delivery_check as audit
from issue_check import VerificationError, read_api


def item_error(number, line, reason):
    location = f"第 {line} 行" if audit.positive(line) else "清单"
    return VerificationError(f"#{number} {location} 替代依据不足，{reason}")


def plain(value):
    return (isinstance(value, str) and value.strip() and value.isprintable()
            and not re.search(r"[<>~`\[\]]", value))


def records(number, ticket):
    decisions = ticket.get("decisions", [])
    if not isinstance(decisions, list):
        raise item_error(number, None, "须逐行列出决策")
    seen = set()
    for row in decisions:
        line = row.get("line") if isinstance(row, dict) else None
        if (not audit.positive(line) or line not in ticket["pending"] or line in seen
                or not audit.positive(row.get("pr")) or row.get("confirmed") is not True
                or not {"line", "original", "scope", "pr", "quote", "confirmed", "verification"}
                <= row.keys() <= {"line", "original", "scope", "pr", "quote", "confirmed",
                                  "verification", "remainder"}
                or not all(plain(row[k]) for k in ("original", "scope", "quote"))
                or row["original"].count(row["scope"]) != 1):
            raise item_error(number, line, "核对原要求、唯一适用范围及正式确认，排除冲突")
        seen.add(line)
        results = [row["verification"]]
        if row["scope"] != row["original"] or "remainder" in row:
            results.append(row.get("remainder"))
        if not all(plain(r) and audit.verified_result(r) and not audit.has_unresolved(r) for r in results):
            raise item_error(number, line, "现行要求和剩余原要求各须独立实测通过")
        yield row


def statements(number, ticket):
    for row in records(number, ticket):
        yield (f"第 {row['line']} 行原要求「{row['original']}」中的「{row['scope']}」"
               f"已由 PR #{row['pr']} 正式取代，依据「{row['quote']}」，现行要求{row['verification']}"
               + ("，其余原要求" + row["remainder"] if row.get("remainder") else ""))


def sources(scope, tickets):
    """把合入身份和可见决策原文绑定到审批，写前及收尾重新取证。"""
    evidence = {}
    for key, ticket in tickets.items():
        number = int(key)
        lines = scope.rows[number][0]["body"].splitlines()
        for row in records(number, ticket):
            index, pr = row["line"], row["pr"]
            error = item_error(number, index, "核对清单原文及后续决策的合并时间、仓库和可见引文")
            if index > len(lines) or re.sub(r"^ *[-+*] \[[ xX]\] +", "", lines[index - 1]) != row["original"]:
                raise error
            if pr not in evidence:
                source = read_api(f"{audit.ROOT}/pulls/{pr}")
                if (source.get("number") != pr or source.get("merged") is not True or source.get("state") != "closed"
                        or source.get("draft") is not False or source["base"]["repo"]["full_name"] != scope.repository
                        or source["base"]["ref"] not in ("main", "reg") or not audit.sha(source.get("merge_commit_sha"))
                        or not isinstance(source.get("body"), str)
                        or datetime.fromisoformat(source["merged_at"].replace("Z", "+00:00"))
                        <= datetime.fromisoformat(scope.pr_info["merged_at"].replace("Z", "+00:00"))):
                    raise error
                evidence[pr] = (source["merge_commit_sha"], source["merged_at"], source["base"]["ref"],
                                source["body"], audit.VisibleBody(source["body_html"], scope.repository).text)
            if any(row["quote"] not in text for text in evidence[pr][-2:]):
                raise error
    return evidence
