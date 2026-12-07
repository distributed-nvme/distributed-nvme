#!/usr/bin/env python3
# Carried 2026-12-06 with the investigation record (see the note atop docs/investigation/README.md): paths rewritten mechanically, nothing else changed.
"""Render the investigation's structured results into markdown, one file per reader report.

Nothing is reworded: every field of every result is written out as returned by the reader.
Usage: gen_evidence.py <scratchpad dir> <scripts dir> <target folder>
"""
import json
import os
import re
import sys

SCRATCH, SCRIPTS, TARGET = sys.argv[1], sys.argv[2], sys.argv[3]

DNV_OLD = '<main-checkout>/'
DNV_NEW = '<project-root>/'
SPDK_ROOT = DNV_NEW + 'spdk-26.09/'
SCRATCH_PREFIX = '<scratch>/'


def short_path(p):
    """Shorten well-known absolute prefixes so that evidence lines stay readable."""
    p = p.replace(SPDK_ROOT, 'spdk-26.09/')
    p = p.replace(DNV_NEW, 'new-repo/')
    p = p.replace(DNV_OLD, 'dnv/')
    p = p.replace(SCRATCH_PREFIX, 'scratchpad/')
    return p


def fence(text):
    text = text.rstrip('\n')
    return '~~~\n' + text + '\n~~~'


def evidence_block(ev, where_key='file', lines_key='lines'):
    out = []
    for e in ev or []:
        where = short_path(str(e.get(where_key, '')).strip())
        lines = str(e.get(lines_key, '')).strip() if lines_key else ''
        tag = ''
        if 'read_or_memory' in e:
            tag = ' (' + e['read_or_memory'] + ')'
        head = '- `' + where + '`' + ((' lines ' + lines) if lines else '') + tag
        out.append(head)
        q = str(e.get('quote', '')).strip('\n')
        if q.strip():
            out.append('')
            out.append('\n'.join('  ' + ln for ln in fence(q).split('\n')))
            out.append('')
    if not out:
        return '- (no evidence listed)'
    return '\n'.join(out)


def bullets(items):
    if not items:
        return '- (none)'
    return '\n'.join('- ' + str(x).strip() for x in items)


def write(rel, text):
    path = os.path.join(TARGET, rel)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, 'w') as f:
        f.write(text.rstrip('\n') + '\n')
    return path


BASIS_NOTE = (
    'Basis words used by the readers: `verified_in_source` = the reader read the code or text that '
    'decides the point; `inferred_from_source` = it follows from what was read, with a reasoning step; '
    '`from_memory_unverified` = the reader\'s own knowledge, not checked; `not_found` = searched and not '
    'found. Nothing in this investigation was built or run, unless a file says so.'
)


def header(title, round_name, when, asked_by, extra=''):
    lines = [
        '# ' + title,
        '',
        '| | |',
        '|---|---|',
        '| Part of | ' + round_name + ' |',
        '| Produced | ' + when + ', by one independent reader (an AI agent) |',
        '| Questions asked | see `raw/workflow_scripts/' + asked_by + '` |',
        '| This file | generated from the reader\'s structured result (`raw/results_json/`); the text is the reader\'s, not edited |',
    ]
    if extra:
        lines.append('| Note | ' + extra + ' |')
    lines += ['', BASIS_NOTE, '',
              'Later checks changed some statements. Before you rely on a finding here, look it up in '
              '`CORRECTIONS.md` and in the matching brief under `topics/`.', '']
    return '\n'.join(lines)


# ---------------------------------------------------------------- round 1: SPDK source facts

FACT_TITLES = {
    'raid1-io': 'SPDK raid1: the IO path and failure handling',
    'raid-assembly-rebuild': 'SPDK raid: superblock, assembly, crash behaviour, rebuild, member management',
    'raid0-shared': 'SPDK raid0 as a shared front device, and per-IO side data through the bdev stack',
    'lvol-core': 'SPDK blobstore and lvol: thin provisioning as a replacement for dm-thin',
    'lvol-features': 'SPDK lvol features: snapshots, clones, external snapshots, thick lvols as sides',
    'nvmf-target': 'SPDK NVMe-oF target: host front end and fence point',
    'ticket-map': 'The ticket spec\'s SPDK code map checked against 26.09, and the plumbing the plan would need',
    'bdev-nvme': 'SPDK bdev_nvme initiator: legs to disk nodes and links between controller nodes',
}


def render_findings_report(key, r, title, round_name, when, script, meaning_key='impact_on_plan',
                           meaning_label='What it means for the plan', extra=''):
    out = [header(title, round_name, when, script, extra)]
    out += ['## The reader\'s summary', '', r['summary'].strip(), '']
    out += ['## Findings', '']
    for f in r['findings']:
        out += ['### ' + f['id'] + '. ' + f['question'].strip(), '',
                '**Answer.** ' + f['answer'].strip(), '',
                '**Basis:** `' + f['basis'] + '`. **Confidence:** ' + f['confidence'] + '.', '',
                '**' + meaning_label + '.** ' + str(f.get(meaning_key, '')).strip(), '',
                '**Evidence.**', '', evidence_block(f.get('evidence')), '']
    if 'work_the_plan_needs' in r:
        out += ['## Work the plan needs (reader\'s list)', '', bullets(r['work_the_plan_needs']), '']
    if 'advice' in r:
        out += ['## Advice (reader\'s list)', '', bullets(r['advice']), '']
    out += ['## Risks (reader\'s list)', '', bullets(r.get('risks')), '']
    out += ['## Questions the reader could not settle', '', bullets(r.get('open_questions')), '']
    return '\n'.join(out)


facts = json.load(open(os.path.join(SCRATCH, 'digest/facts.json')))
index = []
for key, r in facts.items():
    rel = 'evidence/round1_spdk_source/' + key + '.md'
    write(rel, render_findings_report(
        key, r, FACT_TITLES[key], 'Round 1: SPDK 26.09 source facts', '2026-12-03',
        'spdk-plan-facts-wf_9b17ca65-5e3.js',
        extra='The plan under review then still had several active cntlrs (multi-active). SPDK paths are '
              'relative to the SPDK 26.09.0 tree.'))
    index.append((rel, FACT_TITLES[key], len(r['findings'])))

# ---------------------------------------------------------------- round 1: context

context = json.load(open(os.path.join(SCRATCH, 'digest/context.json')))

CTX_TITLES = {
    'dnv-scope': 'dnv today: known limits, and how much the kernel data plane causes',
    'dnv-arch': 'dnv today: the mechanisms built from kernel pieces that an SPDK design must provide again',
    'ticket-safety': 'The ticket design: safety in the multi-active layout',
    'ticket-liveness': 'The ticket design and multi-active: refusals, retries, latency, host behaviour',
    'ops-engineering': 'Shipping an SPDK application as the data plane: engineering and operations',
    'prior-art': 'Prior art: Mayastor, Longhorn v2, the Ceph gateway, NVMe ghost writes',
}
CTX_SCRIPT = 'spdk-plan-context-wf_949e6d11-227.js'
CTX_ROUND = 'Round 1: context and design analysis'


def render_limits(key, r):
    out = [header(CTX_TITLES[key], CTX_ROUND, '2026-12-03', CTX_SCRIPT,
                  'Source: dnv\'s own docs (doc/human/scope.md, doc/human/introduction.md) in the kernel-data-plane repository.')]
    out += ['## The reader\'s summary', '', r['summary'].strip(), '', '## Limits', '']
    for i, x in enumerate(r['limits'], 1):
        out += ['### ' + str(i) + '. ' + x['ref'].strip(), '',
                '**Limit.** ' + x['limit'].strip(), '',
                '**Cause:** ' + x['cause_component'].strip() + '. **Caused by the kernel data plane:** ' +
                x['kernel_caused'] + '. **Kind:** ' + x['severity'] + '.', '',
                '**What a replacement data plane needs.** ' + x['property_a_replacement_needs'].strip(), '',
                '**Evidence.**', '', evidence_block(x.get('evidence')), '']
    out += ['## Kernel changes dnv waits for or works around', '', bullets(r['kernel_changes_dnv_waits_for']), '']
    out += ['## Limits that would stay with any data plane', '', bullets(r['limits_that_would_stay']), '']
    out += ['## Questions the reader could not settle', '', bullets(r.get('open_questions')), '']
    return '\n'.join(out)


def render_mech(key, r):
    out = [header(CTX_TITLES[key], CTX_ROUND, '2026-12-03', CTX_SCRIPT,
                  'Source: dnv\'s design docs (doc/llm/architecture.md, cnagent.md, dnagent.md) and Go code in the kernel-data-plane repository.')]
    out += ['## The reader\'s summary', '', r['summary'].strip(), '', '## Mechanisms', '']
    for i, x in enumerate(r['mechanisms'], 1):
        out += ['### ' + str(i) + '. ' + x['name'].strip(), '',
                '**What it does today.** ' + x['what_it_does'].strip(), '',
                '**Kernel piece and the property dnv relies on.** ' + x['kernel_piece_and_property_relied_on'].strip(), '',
                '**Mentioned in the plan of 2026-12-03:** ' + x['mentioned_in_plan'] + '.', '',
                '**What an SPDK design must provide.** ' + x['what_an_spdk_design_must_provide'].strip(), '',
                '**Evidence.**', '', evidence_block(x.get('evidence')), '']
    out += ['## Things the plan of 2026-12-03 did not mention', '', bullets(r['things_the_plan_does_not_mention']), '']
    out += ['## How much of dnv is tied to the kernel data plane', '', r['rewrite_scope'].strip(), '']
    out += ['## Questions the reader could not settle', '', bullets(r.get('open_questions')), '']
    return '\n'.join(out)


def render_issues(key, r, title, round_name, when, script, extra=''):
    out = [header(title, round_name, when, script, extra)]
    out += ['## The reader\'s summary', '', r['summary'].strip(), '', '## Issues', '']
    for x in r['issues']:
        out += ['### ' + x['id'] + '. ' + x['title'].strip(), '',
                '**Severity:** ' + x['severity'] + '. **Kind:** ' + x['kind'] + '. **Basis:** `' + x['basis'] + '`.', '',
                '**Analysis.** ' + x['analysis'].strip(), '',
                '**Fix, rule or lesson.** ' + x['fix_or_rule_to_add'].strip(), '',
                '**Evidence.**', '', evidence_block(x.get('evidence')), '']
    out += ['## Claim checks', '']
    for c in r['claim_checks']:
        out += ['- **Claim:** ' + c['claim'].strip(), '  **Verdict:** ' + c['verdict'] + '.',
                '  **Reasoning.** ' + c['reasoning'].strip(), '']
    out += ['## Recommendations (reader\'s list)', '', bullets(r['recommendations']), '']
    out += ['## Questions the reader could not settle', '', bullets(r.get('open_questions')), '']
    return '\n'.join(out)


for key, r in context.items():
    rel = 'evidence/round1_context/' + key + '.md'
    if key == 'dnv-scope':
        text = render_limits(key, r)
        n = len(r['limits'])
    elif key == 'dnv-arch':
        text = render_mech(key, r)
        n = len(r['mechanisms'])
    else:
        extra = ''
        if key.startswith('ticket'):
            extra = ('This is about serving one volume from several controller nodes at once. The author '
                     'set that aside on 2026-12-04; the analysis is kept for when it is taken up again.')
        if key == 'prior-art':
            extra = 'Web sources were read by the reader on 2026-12-03/04; URLs are in the evidence lines.'
        text = render_issues(key, r, CTX_TITLES[key], CTX_ROUND, '2026-12-03', CTX_SCRIPT, extra)
        n = len(r['issues'])
    write(rel, text)
    index.append((rel, CTX_TITLES[key], n))

# ---------------------------------------------------------------- round 2: verification


def claims_from_script(script_name, pattern):
    text = open(os.path.join(SCRIPTS, script_name)).read()
    found = {}
    for m in re.finditer(pattern, text, re.M):
        found[m.group(1)] = m.group(2).strip()
    return found


V1_SCRIPT = 'spdk-plan-verify-wf_0ad4a0ba-950.js'
v1_claims = claims_from_script(V1_SCRIPT, r'^([RLNBT]\d\.\d) (.+)$')
verify1 = json.load(open(os.path.join(SCRATCH, 'digest/verify1.json')))

V1_TITLES = {
    'raid1-durability': 'Re-check: SPDK raid1 durability claims',
    'raid-assembly': 'Re-check: SPDK raid assembly, rebuild and member claims',
    'lvol-write-path': 'Re-check: lvol and blobstore write path claims',
    'lvol-load-growth-snapshot': 'Re-check: lvol load, growth and snapshot claims',
    'nvmf-fence-and-errors': 'Re-check: NVMe-oF target fence and error claims',
    'bdev-nvme': 'Re-check: bdev_nvme claims',
    'ticket-plumbing': 'Re-check: ticket plumbing claims',
}

VERDICT_NOTE = ('Verdict words: `confirmed` = the code establishes the claim as worded; `partly_correct` = true in '
                'part, the correction says what is wrong or missing; `refuted` = the code shows otherwise; '
                '`cannot_tell` = could not be established either way. A second, independent reader produced '
                'each verdict by reading the code again and trying to refute the claim.')

missing_claims = []
for key, r in verify1.items():
    rel = 'evidence/round2_verification/spdk_' + key + '.md'
    out = [header(V1_TITLES[key], 'Round 2: adversarial re-check of round 1 claims against SPDK 26.09 source',
                  '2026-12-04', V1_SCRIPT), VERDICT_NOTE, '', '## Verdicts', '']
    for v in r['verdicts']:
        claim = v1_claims.get(v['id'])
        if claim is None:
            missing_claims.append(v['id'])
            claim = '(claim text not found in the script)'
        out += ['### ' + v['id'] + ': ' + v['verdict'] + ' (confidence ' + v['confidence'] + ')', '',
                '**Claim as tested.** ' + claim, '',
                '**Correction or qualification.** ' + (v['correction'].strip() or '(none)'), '',
                '**Evidence.**', '', evidence_block(v.get('evidence')), '']
    out += ['## Other findings of this reader', '', bullets(r.get('other_findings')), '']
    write(rel, '\n'.join(out))
    index.append((rel, V1_TITLES[key], len(r['verdicts'])))

V2_SCRIPT = 'spdk-plan-verify-2-wf_1aee24e7-e82.js'
v2_claims = {}
v2_claims.update(claims_from_script(V2_SCRIPT, r'^([HM]\d+)\. (.+)$'))
v2_claims.update(claims_from_script(V2_SCRIPT, r'^\s+(D\d+)\. (.+)$'))
v2_claims.update(claims_from_script(V2_SCRIPT, r'^(P\d+)\. (.+)$'))
amended = claims_from_script(V2_SCRIPT, r'^\s+(A\d+)\. (.+)$')
verify2 = json.load(open(os.path.join(SCRATCH, 'digest/verify2.json')))

V2_TITLES = {
    'linux-host-mechanics': 'Re-check: Linux NVMe host driver and block layer (tags, command identifiers, retries)',
    'linux-host-multipath': 'Re-check: Linux native NVMe multipath and connection handling',
    'ticket-design-breaker': 'Attack on the amended ticket design (multi-active)',
    'prior-art-recheck': 'Re-check: prior-art facts',
}

for key, r in verify2.items():
    rel = 'evidence/round2_verification/' + key + '.md'
    extra = ''
    if key == 'ticket-design-breaker':
        extra = ('About serving one volume from several controller nodes; set aside by the author on 2026-12-04. '
                 'Its lessons on fencing, takeover order and mirror consistency apply to a single active cntlr too.')
    out = [header(V2_TITLES[key], 'Round 2: second verification (Linux host source, design attack, prior art)',
                  '2026-12-04', V2_SCRIPT, extra), VERDICT_NOTE, '']
    if r.get('source_read'):
        out += ['## What this reader read', '', r['source_read'].strip(), '']
    if key == 'ticket-design-breaker':
        out += ['## The amended rules that were attacked', '',
                'An earlier analyst had proposed these additions to the ticket spec for the multi-active layout:', '']
        for aid in sorted(amended, key=lambda s: int(s[1:])):
            out.append('- **' + aid + '.** ' + amended[aid])
        out.append('')
    out += ['## Verdicts', '']
    for v in r['verdicts']:
        claim = v2_claims.get(v['id'])
        if claim is None:
            missing_claims.append(v['id'])
            claim = '(claim text not found in the script)'
        conf = v.get('confidence', '')
        out += ['### ' + v['id'] + ': ' + v['verdict'] + ((' (confidence ' + conf + ')') if conf else ''), '',
                '**Claim as tested.** ' + claim, '',
                '**Correction or qualification.** ' + (v['correction'].strip() or '(none)'), '']
        if v.get('reasoning'):
            out += ['**Reasoning.** ' + v['reasoning'].strip(), '']
        if 'evidence' in v:
            out += ['**Evidence.**', '', evidence_block(v.get('evidence'), where_key='where', lines_key=None), '']
    if r.get('breaking_schedules'):
        out += ['## Schedules that break the amended design', '']
        for b in r['breaking_schedules']:
            out += ['### ' + b['title'].strip() + ' (confidence ' + b['confidence'] + ')', '',
                    '**Steps.** ' + b['steps'].strip(), '',
                    '**Outcome.** ' + b['outcome'].strip(), '',
                    '**Missing rule.** ' + b['which_rule_is_missing'].strip(), '']
        out += ['## Are the amended rules sufficient?', '', r['rules_judged_sufficient_or_not'].strip(), '']
    out += ['## Other findings of this reader', '', bullets(r.get('other_findings')), '']
    write(rel, '\n'.join(out))
    index.append((rel, V2_TITLES[key], len(r['verdicts'])))

# ---------------------------------------------------------------- round 3: custom modules

allr = json.load(open(os.path.join(SCRATCH, 'digest2/all.json')))
R3_SCRIPT = 'spdk-custom-modules-review-wf_3aa065fe-365.js'
R3_ROUND = 'Round 3: the custom mirror and suspend-module proposal (single active cntlr)'

R3_FACT_TITLES = {
    'module-api-and-suspend': 'Out-of-tree bdev modules, and suspend/resume built on SPDK\'s quiesce',
    'mirror-needs': 'What a custom mirror must cope with between an lvol store above and bdev_nvme legs below',
    'kernel-raid-designs': 'Linux md raid1, the lockless bitmap, dm mirror and dm-clone as design material',
    'blobstore-patches': 'Which changes to SPDK\'s blobstore and lvol code cannot be avoided',
}
for key, r in allr['facts'].items():
    rel = 'evidence/round3_custom_modules/facts_' + key + '.md'
    write(rel, render_findings_report(
        key, r, R3_FACT_TITLES[key], R3_ROUND, '2026-12-04', R3_SCRIPT,
        meaning_key='meaning_for_the_design', meaning_label='What it means for the design'))
    index.append((rel, R3_FACT_TITLES[key], len(r['findings'])))

# the draft that was attacked
script_text = open(os.path.join(SCRIPTS, R3_SCRIPT)).read()
m = re.search(r'const DRAFT = `\n(.*?)\n`\n', script_text, re.S)
draft = m.group(1).strip() if m else '(draft text not found in the script)'
write('evidence/round3_custom_modules/draft_recommendation_R_as_attacked.md', '\n'.join([
    '# The draft recommendation "R" that the three skeptics attacked',
    '',
    '**This draft is NOT the advice that was given.** The reviewer wrote it on 2026-12-04, before answering the '
    'author\'s follow-up message, and handed it to three skeptics to break. They broke several parts of it. '
    'The corrected design is in `topics/08_custom_mirror_gate_and_layering.md`; the list of what changed is in '
    '`CORRECTIONS.md`. The draft is kept because the attack reports quote its item numbers (R1 to R10).',
    '',
    '---',
    '',
    draft,
]))
index.append(('evidence/round3_custom_modules/draft_recommendation_R_as_attacked.md',
              'The draft recommendation R, as attacked (superseded)', 10))

R3_ATTACK_TITLES = {
    'mirror-protocol-breaker': 'Attack on the draft mirror and takeover protocol (R4, R5)',
    'layering-and-shape-skeptic': 'Attack on the draft layering: thin above or under the mirror, slices, growth, clone',
    'spdk-integration-skeptic': 'Attack on the draft\'s fit with SPDK 26.09: bring-up, teardown, holds, patches, costs',
}
for key, r in allr['attacks'].items():
    rel = 'evidence/round3_custom_modules/attack_' + key + '.md'
    out = [header(R3_ATTACK_TITLES[key], R3_ROUND, '2026-12-04', R3_SCRIPT,
                  'The item numbers R1 to R10 refer to `draft_recommendation_R_as_attacked.md` in this folder.')]
    out += ['## The skeptic\'s overall verdict', '', r['overall_verdict'].strip(), '', '## Objections', '']
    for o in r['objections']:
        out += ['### ' + o['id'] + ' (' + o['severity'] + ')', '',
                '**Target:** ' + o['target'].strip(), '',
                '**Objection.** ' + o['objection'].strip(), '',
                '**Proposed change.** ' + o['proposed_change'].strip(), '',
                '**Basis:** `' + o['basis'] + '`.', '',
                '**Evidence.**', '', evidence_block(o.get('evidence')), '']
    if r.get('breaking_schedules'):
        out += ['## Schedules that break the draft', '']
        for b in r['breaking_schedules']:
            out += ['### ' + b['title'].strip() + ' (confidence ' + b['confidence'] + ')', '',
                    '**Steps.** ' + b['steps'].strip(), '',
                    '**Outcome.** ' + b['outcome'].strip(), '',
                    '**Missing rule.** ' + b['missing_rule'].strip(), '']
    out += ['## What the skeptic tried to break and could not', '', bullets(r.get('what_holds')), '']
    out += ['## Changes the skeptic recommends', '', bullets(r.get('recommended_changes')), '']
    out += ['## Questions the skeptic could not settle', '', bullets(r.get('open_questions')), '']
    write(rel, '\n'.join(out))
    index.append((rel, R3_ATTACK_TITLES[key], len(r['objections'])))

# ---------------------------------------------------------------- report
print('files written:', len(index))
for rel, title, n in index:
    size = os.path.getsize(os.path.join(TARGET, rel))
    print('%7d  %3d items  %s' % (size, n, rel))
print('claims parsed: verify1', len(v1_claims), 'verify2', len(v2_claims), 'amended', len(amended))
print('missing claim texts:', missing_claims)
json.dump(index, open(os.path.join(SCRATCH, 'tools/evidence_index.json'), 'w'))
