import hashlib, json

def digest(slug, ref, archive, title, description, changes):
    value = {
        'version': 1, 'project_slug': slug, 'ref': ref,
        'archive_sha256': archive, 'title': title,
        'description': description, 'changes': changes,
    }
    return hashlib.sha256(json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(',', ':')).encode()).hexdigest()

def sha(b):
    return hashlib.sha256(b).hexdigest()

cases = []
slug = 'atalhos-cloudif-iff1860746'
ref = 'main'
archive = sha(b'archive-bytes')

content = b'hello\n'
c1 = [{
    'operation': 'create', 'path': 'site/index.html',
    'content_base64': 'aGVsbG8K', 'content_sha256': sha(content), 'size': len(content),
}]
cases.append(('create-inline', slug, ref, archive, 'Ajusta a página inicial', 'Descrição simples.', c1))

c2 = [{
    'operation': 'update', 'path': 'site/pages/about.html', 'effective_path': 'site/about.html',
    'content_base64': 'aGVsbG8K', 'content_sha256': sha(content), 'size': len(content),
    'expected_sha256': sha(b'old'),
}, {
    'operation': 'delete', 'path': 'site/old.html', 'expected_sha256': sha(b'bye'),
}]
cases.append(('update-delete', slug, ref, archive, 'Limpeza', 'Remove páginas antigas.', c2))

c3 = [{
    'operation': 'mkdir', 'path': 'site/assets',
    'content_base64': '', 'content_sha256': sha(b''), 'size': 0,
}]
cases.append(('mkdir', slug, ref, archive, 'Cria pasta', '', c3))

c4 = [{
    'operation': 'create', 'path': 'site/quote"back\\slash.html',
    'content_base64': 'aGVsbG8K', 'content_sha256': sha(content), 'size': len(content),
}]
cases.append(('escaping', slug, ref, archive, 'Título com "aspas" e \\ barra', 'Descrição com \b backspace e ação: <tag> & fim', c4))

c5 = [{
    'operation': 'create', 'path': 'site/art.bin', 'artifact_id': 'art_' + 'a' * 24,
    'content_sha256': sha(b'\x00\x01\x02'), 'size': 3,
}]
cases.append(('artifact', slug, ref, archive, 'Artefato binário', 'Conteúdo binário.', c5))

for name, s, r, a, t, d, ch in cases:
    print(name, digest(s, r, a, t, d, ch))
