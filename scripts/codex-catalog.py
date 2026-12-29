"""Rebuild or verify the audited Codex client metadata, never the route list."""

import argparse
import hashlib
import json
from pathlib import Path
from urllib.request import urlopen


OUT = Path(__file__).resolve().parents[1] / 'internal/responses/catalog'
SOURCE = 'https://raw.githubusercontent.com/openai/codex/rust-v{}/codex-rs/models-manager/models.json'
SHA256 = '46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb'
VERSIONS = ('0.179.0', '0.180.0')
BASELINE = '0.180.0'
SLUGS = (
    'gpt-6.3-astra', 'gpt-6.2-sol', 'gpt-6.2-astra', 'gpt-6-astra',
    'gpt-6.1-sol', 'gpt-6.1-terra', 'gpt-6-sol', 'gpt-6-luna',
    'gpt-5.6-sol', 'gpt-5.6-terra', 'gpt-5.6-luna',
    'gpt-daybreak-blue-latest', 'gpt-daybreak-red-latest', 'gpt-5.5',
)
NODE_REVIEW_REQUIRED = {
    'gpt-6.3-astra', 'gpt-6.2-sol', 'gpt-6.2-astra', 'gpt-6-astra',
    'gpt-6.1-sol', 'gpt-6.1-terra', 'gpt-6-sol',
}
ASTRA_EXPERIMENT_FIELDS = (
    'model_messages', 'tool_mode', 'apply_patch_tool_type', 'multi_agent_version',
    'node_repl_auto_review_required', 'support_verbosity', 'supports_image_detail_original',
    'include_skills_usage_instructions', 'include_plugin_usage_instructions',
    'include_apps_usage_instructions', 'shell_type', 'context_window', 'max_context_window',
    'truncation_policy',
)


def reviewed_fields(model):
    slug = model['slug']
    levels = [{'effort': item['effort'], 'description': item['description']}
              for item in model['supported_reasoning_levels']]
    efforts = {level['effort'] for level in levels}
    if (len(efforts) != len(levels) or not all(
            isinstance(value, str) and value.strip() for item in levels for value in item.values())):
        raise SystemExit(f'{slug}: review duplicate or invalid supported_reasoning_levels')
    ordinary = efforts - {'ultra', 'persistent'}
    if model['default_reasoning_level'] not in ordinary:
        raise SystemExit(f'{slug}: review default_reasoning_level against supported levels')
    mapping = model.get('multi_agent_reasoning_effort')
    if mapping is not None and ('ultra' not in efforts or mapping not in ordinary):
        raise SystemExit(f'{slug}: review multi_agent_reasoning_effort against supported levels')
    if ('persistent' in efforts) != (slug == 'gpt-6.3-astra'):
        raise SystemExit(f'{slug}: review persistent instructions and turn budget')

    messages = model['model_messages']
    template = messages.get('instructions_template')
    if not isinstance(template, str) or not template.strip() or messages.get('instructions_variables'):
        raise SystemExit(f'{slug}: review literal instructions template')
    if slug == 'gpt-5.5':
        # Native parallel calls do not declare a multi_tool_use namespace.
        unavailable = ' You use `multi_tool_use.parallel` for that parallelism, and only that.'
        if template.count(unavailable) != 1 or template.count('multi_tool_use.parallel') != 1:
            raise SystemExit(f'{slug}: review parallel tool instruction')
        template = template.replace(unavailable, '', 1)
    mode = model.get('tool_mode')
    if (mode != (None if slug == 'gpt-5.5' else 'code_mode_only')
            or model.get('shell_type') != 'shell_command' or model.get('apply_patch_tool_type') != 'freeform'
            or model.get('node_repl_auto_review_required') is not (slug in NODE_REVIEW_REQUIRED)):
        raise SystemExit(f'{slug}: review tool declarations and Node REPL protection')

    policy = model['truncation_policy']
    fields = {
        'model_messages': {'instructions_template': template},
        'shell_type': model['shell_type'],
        'apply_patch_tool_type': model['apply_patch_tool_type'],
        'supported_reasoning_levels': levels,
        'default_reasoning_level': model['default_reasoning_level'],
        'supports_image_detail_original': model['supports_image_detail_original'],
        'support_verbosity': model['support_verbosity'],
        'default_verbosity': model['default_verbosity'],
        'truncation_policy': {'mode': policy['mode'], 'limit': policy['limit']},
    }
    if slug in NODE_REVIEW_REQUIRED:
        fields['node_repl_auto_review_required'] = True
    for key in ('tool_mode', 'multi_agent_version', 'multi_agent_reasoning_effort'):
        if model.get(key) is not None:
            fields[key] = model[key]
    if 'persistent' in efforts:
        budget = messages['persistent_turn_budget']
        fields['model_messages'].update({
            'persistent_instructions': messages['persistent_instructions'],
            'persistent_turn_budget': {k: budget[k] for k in (
                'instructions', 'deadline_template', 'budget_seconds', 'refresh_interval_seconds',
            )},
        })
    return fields


def build(directory):
    # These tags have identical catalog bytes. Split the snapshot before adding a divergent tag.
    for version in VERSIONS:
        if directory:
            raw = (directory / f'{version}.json').read_bytes()
        else:
            with urlopen(SOURCE.format(version), timeout=30) as response:
                raw = response.read()
        digest = hashlib.sha256(raw).hexdigest()
        if digest != SHA256:
            raise SystemExit(f'{version}: review changed source SHA-256 {digest}')
        if version == BASELINE:
            models = json.loads(raw)['models']
    if len(set(SLUGS)) != len(SLUGS):
        raise SystemExit('Review duplicate slug in registered models')
    registered = {}
    for slug in SLUGS:
        matches = [m for m in models if m['slug'] == slug]
        if len(matches) != 1:
            raise SystemExit(f'{slug}: review catalog, expected exactly one entry, found {len(matches)}')
        registered[slug] = matches[0]
    snapshot = {
        'modified_notice': 'Modified by RelayGauge: selected and adapted from the OpenAI Codex model catalog.',
        'version': BASELINE, 'source_sha256': SHA256,
        'models': {slug: reviewed_fields(m) for slug, m in registered.items()},
    }

    # Keep the previously audited Astra experiment isolated from the new snapshot.
    model = registered['gpt-6.3-astra']
    fields = {key: model[key] for key in ASTRA_EXPERIMENT_FIELDS}
    fields['experimental_supported_tools'] = [
        name for name in model['experimental_supported_tools'] if name == 'multi_agent_v2_in_code_mode'
    ]
    experiment = {'versions': VERSIONS, 'source_sha256': SHA256, 'fields': fields}
    return {'astra.json': experiment, 'models.json': snapshot}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source-dir', type=Path, help='offline directory containing <version>.json')
    parser.add_argument('--write', action='store_true', help='replace checked-in snapshot')
    args = parser.parse_args()
    for name, data in build(args.source_dir).items():
        path = OUT / name
        snapshot = (json.dumps(data, indent=2, ensure_ascii=False) + '\n').encode()
        if args.write:
            path.write_bytes(snapshot)
        elif path.read_bytes() != snapshot:
            raise SystemExit(f'{name} mismatch; review --write and git diff')
        print(f'{name} SHA-256:', hashlib.sha256(snapshot).hexdigest())
