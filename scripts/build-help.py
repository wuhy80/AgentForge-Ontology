"""Build one published help catalogue from reviewed Markdown sources."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import shutil

ROOT = Path(__file__).resolve().parents[1]
SOURCE = ROOT / 'docs/帮助'
OUTPUTS = [ROOT / 'apps/web/src/features/help/catalog.generated.json',
           ROOT / 'services/metadata/helpdocs/catalog.generated.json']


def plain(text):
    text = re.sub(r'^```[^\n]*$', '', text, flags=re.M)
    text = re.sub(r'!\[[^\]]*\]\([^)]+\)', '', text)
    text = re.sub(r'\[([^\]]+)\]\([^)]+\)', r'\1', text)
    return re.sub(r'[`*_>#]', '', text).strip()


def catalogue():
    articles = []
    for file in sorted(SOURCE.glob('*.md')):
        source = file.read_text(encoding='utf-8-sig').replace('\r\n', '\n')
        match = re.fullmatch(r'---\n(.*?)\n---\n(.*)', source, re.S)
        if not match:
            raise ValueError(f'{file.name}: 缺少元数据')
        metadata = dict(line.split(': ', 1) for line in match[1].splitlines())
        if set(metadata) != {'id', 'title', 'summary', 'category', 'related'}:
            raise ValueError(f'{file.name}: 元数据键不合法')
        if not re.fullmatch(r'[a-z][a-z0-9-]{1,60}', metadata['id']):
            raise ValueError(f'{file.name}: 文章ID不合法')
        metadata['related'] = [value.strip() for value in metadata['related'].split(',') if value.strip()]
        sections = []
        matches = list(re.finditer(r'^## (.+?) \{#([a-z][a-z0-9-]+)\}\s*$', match[2], re.M))
        if not matches or match[2][:matches[0].start()].strip():
            raise ValueError(f'{file.name}: 正文必须由有稳定ID的二级标题组成')
        for index, heading in enumerate(matches):
            body = match[2][heading.end():matches[index + 1].start() if index + 1 < len(matches) else None].strip()
            if body.count('```') % 2:
                raise ValueError(f'{file.name}: 代码块未闭合')
            # The workbench renders simple pipe tables with a row label in column one.
            for block in re.split(r'\n\s*\n', body):
                if not block.startswith('|'):
                    continue
                rows = [line.split('|') for line in block.splitlines()]
                if (len(rows) < 3 or len(rows[0]) < 4
                        or any(row[0] or row[-1] or len(row) != len(rows[0]) for row in rows)
                        or any(not cell.strip() for cell in rows[0][1:-1])
                        or any(not row[1].strip() for row in rows[2:])
                        or any(not re.fullmatch(r':?-{3,}:?', cell.strip()) for cell in rows[1][1:-1])):
                    raise ValueError(f'{file.name}#{heading[2]}: 请检查表头、分隔行、行标题和列数')
            sections.append({'id': heading[2], 'title': heading[1], 'body': body, 'text': plain(body)})
            for image in re.findall(r'!\[[^\]]+\]\(([^)]+)\)', body):
                if not image.startswith('images/') or not (SOURCE / image).is_file():
                    raise ValueError(f'{file.name}: 图片不存在或不是本地帮助图片: {image}')
        if len({section['id'] for section in sections}) != len(sections):
            raise ValueError(f'{file.name}: 小节ID重复')
        metadata['sections'] = sections
        articles.append(metadata)
    order = ['getting-started', 'modeling', 'relationships', 'evolution', 'query', 'importing', 'history', 'automation', 'permissions', 'mcp', 'troubleshooting', 'performance']
    articles.sort(key=lambda article: order.index(article['id']) if article['id'] in order else len(order))
    by_id = {article['id']: article for article in articles}
    if len(by_id) != len(articles) or not articles:
        raise ValueError('目录为空或文章ID重复')
    for article in articles:
        for related in article['related']:
            if related not in by_id:
                raise ValueError(f"{article['id']}: 相关主题不存在: {related}")
        for section in article['sections']:
            for target in re.findall(r'(?<!!)\[[^\]]+\]\(([^)]+)\)', section['body']):
                if target.startswith(('https://', 'http://')):
                    continue
                target_article, _, target_section = target.partition('#')
                candidate = by_id.get(target_article.removesuffix('.md') or article['id'])
                if not candidate or target_section and not any(item['id'] == target_section for item in candidate['sections']):
                    raise ValueError(f"{article['id']}: 主题/小节链接失效: {target}")
    raw = json.dumps(articles, ensure_ascii=False, sort_keys=True, separators=(',', ':')).encode()
    revision = hashlib.sha256(raw).hexdigest()
    return json.dumps({'formatVersion': 1, 'revision': revision, 'articles': articles}, ensure_ascii=False, indent=2) + '\n'


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--check', action='store_true')
    args = parser.parse_args()
    result = catalogue()
    for output in OUTPUTS:
        if args.check:
            if not output.exists() or output.read_text(encoding='utf-8') != result:
                raise ValueError(f'生成目录过期: {output.relative_to(ROOT)}')
        else:
            output.parent.mkdir(parents=True, exist_ok=True)
            output.write_text(result, encoding='utf-8', newline='\n')
    destination = ROOT / 'apps/web/public/help/images'
    for source in (SOURCE / 'images').glob('*'):
        target = destination / source.name
        if args.check:
            if not target.exists() or target.read_bytes() != source.read_bytes():
                raise ValueError(f'图片副本过期: {target.relative_to(ROOT)}')
        else:
            destination.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(source, target)
    print(f"帮助目录 {'检查' if args.check else '生成'}通过：{len(json.loads(result)['articles'])} 篇，修订 {json.loads(result)['revision'][:12]}")


if __name__ == '__main__':
    main()
