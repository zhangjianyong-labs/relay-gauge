"""Single-node upgrade steps. The caller holds the deployment lock throughout."""
import datetime as dt
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time


def require(condition, reason):
    if not condition:
        raise RuntimeError(reason)


def private(path, directory=False):
    info = path.lstat()
    require(path.is_absolute() and not path.is_symlink() and info.st_uid == os.getuid()
            and not info.st_mode & 0o077 and (path.is_dir() if directory else path.is_file()),
            '升级配置、控制程序或备份目录不属于当前用户或权限过宽')


def digest(path):
    result = hashlib.sha256()
    with path.open('rb') as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b''):
            result.update(chunk)
    return result.hexdigest()


def config_manifest(directory):
    result = {}
    optional = ('access-password', 'service-nodes.json')
    for name in ('mysql.json', 'master-key', 'node-id', *optional):
        path = directory / name
        if name in optional and not os.path.lexists(path):
            continue
        require(not path.is_symlink() and path.is_file(), '必需配置缺失或文件类型异常')
        result[name] = digest(path)
    return result


# Mirror endpointJobsDrained. This read-only poll is not a fence; the server
# repeats the check under lock at activation. Refuse unknown legacy schemas.
BUSY = """SELECT EXISTS(SELECT 1 FROM generation_jobs WHERE phase IN ('queued','running')) OR
 EXISTS(SELECT 1 FROM model_fingerprint_runs WHERE status IN ('queued','running')) OR
 EXISTS(SELECT 1 FROM codex_relay_requests WHERE status='running') OR
 EXISTS(SELECT 1 FROM station_egress_settings WHERE JSON_UNQUOTE(JSON_EXTRACT(
 CONVERT(snapshot USING utf8mb4),'$.probe.status'))='running') OR
 NOT EXISTS(SELECT 1 FROM relay_sync_batch WHERE id=1 AND (LENGTH(state)=0 OR
 LOWER(COALESCE(JSON_UNQUOTE(JSON_EXTRACT(CONVERT(state USING utf8mb4),'$.status')),
 JSON_UNQUOTE(JSON_EXTRACT(CONVERT(state USING utf8mb4),'$.Status')),'')) NOT IN ('running','paused')))"""


class Upgrade:
    def __init__(self, config, work):
        self.config, self.work = config, work
        self.files = config_manifest(config)
        self.gate = Path(os.environ['RELAYGAUGE_UPGRADE_GATE'])
        self.root = Path(os.environ['RELAYGAUGE_BACKUP_DIR'])
        cnf = Path(os.environ['RELAYGAUGE_BACKUP_CNF'])
        private(self.gate)
        private(self.root, directory=True)
        private(cnf)
        for path in (self.root, self.gate, cnf):
            require(not path.resolve().is_relative_to(Path.cwd()), '私有升级配置及备份目录必须位于仓库外')
        require(os.access(self.gate, os.X_OK), '升级控制程序不可执行')
        settings = json.loads((config / 'mysql.json').read_text())
        target = settings['expected_target']
        self.database = settings['database']
        self.identity = target['database_id']
        self.node = (config / 'node-id').read_text().strip()
        require(re.fullmatch('[0-9a-f]{32}', self.node) and re.fullmatch('[0-9a-f]{32}', self.identity)
                and self.database == target['database'] and re.fullmatch('[a-zA-Z0-9_]+', self.database),
                '数据库或节点标识不合法')
        nodes = config / 'service-nodes.json'
        if os.path.lexists(nodes):
            require([n['id'] for n in json.loads(nodes.read_text())] == [self.node], '多实例请使用协调升级流程')
        # MySQL 8.0 clients can still read a login file with --defaults-file.
        self.env = {k: v for k, v in os.environ.items() if not k.startswith('MYSQL_')}
        self.env['MYSQL_TEST_LOGIN_FILE'] = '/dev/null/.mylogin.cnf'
        self.options = [f'--defaults-file={cnf}', '--protocol=socket',
                        '--socket=' + settings['unix_socket']]
        server, database, identity, account = self.query(
            'SELECT @@server_uuid,DATABASE(),database_id,CURRENT_USER() FROM relaygauge_database_identity WHERE id=1'
        ).split('\t')
        require(server.lower() == target['server_uuid'].lower() and database == self.database
                and identity == self.identity, '备份连接与预期目标不符')
        require(account and account != target['account'], '不能使用应用账户备份')
        # The runtime user cannot enumerate triggers. Require explicit grants on
        # this schema, not a count of zero returned by a restricted account.
        grants = self.query("""SELECT COUNT(DISTINCT PRIVILEGE_TYPE) FROM information_schema.SCHEMA_PRIVILEGES
 WHERE REPLACE(TABLE_SCHEMA,CHAR(92),'')=DATABASE() AND PRIVILEGE_TYPE IN ('SELECT','TRIGGER') AND
 GRANTEE=CONCAT(QUOTE(SUBSTRING_INDEX(CURRENT_USER(),'@',1)),'@',QUOTE(SUBSTRING_INDEX(CURRENT_USER(),'@',-1)))""")
        require(grants == '2', '请核对独立备份账户的库级 SELECT 和 TRIGGER 权限')
        self.objects = self.query("""SELECT 'table',table_name FROM information_schema.tables
 WHERE table_schema=DATABASE() UNION ALL SELECT 'trigger',trigger_name FROM information_schema.triggers
 WHERE trigger_schema=DATABASE() ORDER BY 1,2""").splitlines()
        self.binding = [self.identity, self.node, self.files]

    def query(self, sql, timeout=20):
        return subprocess.run(['mysql', *self.options, '--connect-timeout=5', '-BN', self.database, '-e', sql],
                              check=True, env=self.env, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                              text=True, timeout=timeout).stdout.rstrip('\n')

    def control(self, action):
        return subprocess.run(['timeout', '-k', '10s', '60s', self.gate, action], check=True,
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL).stdout

    def phase(self):
        if 'table\tendpoint_migration' not in self.objects:
            return 'legacy'
        return self.query('SELECT phase FROM endpoint_migration WHERE id=1')

    def pause(self):
        require(self.phase() in ('active', 'legacy', 'prepared'), '迁移冻结或状态未知')
        (self.work / 'binding').write_text(json.dumps(self.binding))
        self.control('pause')
        deadline = time.monotonic() + 120
        while True:
            remaining = deadline - time.monotonic()
            require(remaining > 0, '等待现有任务排空超时')
            busy = self.query(BUSY, timeout=min(20, remaining))
            remaining = deadline - time.monotonic()
            require(remaining > 0, '等待现有任务排空超时')
            if busy == '0':
                return
            time.sleep(min(2, remaining))

    def fence(self):
        proof = json.loads(self.control('fenced'))
        require(proof.get('old_fenced') is True and proof.get('database_id') == self.identity
                and proof.get('nodes') == [self.node], '无法证明旧版隔离或完整节点清单不一致')
        require(self.query(BUSY) == '0', '停写后仍有未排空任务')
        if 'table\tendpoint_workers' in self.objects:
            require(not self.workers(), '停写后仍有活动实例')

    def workers(self):
        return self.query("""SELECT node_id FROM endpoint_workers
 WHERE IS_USED_LOCK(CONCAT('relaygauge:instance:',instance_id)) IS NOT NULL""").splitlines()

    def dump(self, path):
        args = ['timeout', '-k', '10s', '30m', 'mysqldump', *self.options, '--single-transaction', '--skip-lock-tables', '--no-tablespaces',
                '--set-gtid-purged=OFF', '--column-statistics=0', '--hex-blob', '--triggers', self.database]
        with path.open('xb') as output, gzip.GzipFile(fileobj=output, mode='wb', compresslevel=3) as archive:
            with subprocess.Popen(args, env=self.env, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as proc:
                try:
                    shutil.copyfileobj(proc.stdout, archive)
                    require(proc.wait() == 0, '导出数据库失败')
                except BaseException:
                    proc.kill()
                    raise
        # Read through the gzip trailer (CRC), not just the first few bytes.
        found = []
        has_identity = False
        with gzip.open(path, 'rb') as archive:
            for line in archive:
                if line.startswith(b'INSERT INTO `relaygauge_database_identity` VALUES '):
                    has_identity = f"'{self.identity}'".encode() in line
                elif m := re.match(rb'^CREATE TABLE `([^`]+)`', line):
                    found.append('table\t' + m[1].decode())
                elif m := re.match(rb'^/\*!\d+ CREATE.*?\bTRIGGER `([^`]+)`', line):
                    found.append('trigger\t' + m[1].decode())
        require(has_identity, '备份缺失目标库身份记录')
        require(found and sorted(found) == sorted(self.objects), '备份表或触发器清单不一致')

    def backup(self):
        self.fence()
        phase = self.phase()
        require(phase in ('legacy', 'prepared', 'active'), '迁移冻结或状态未知')
        directory = Path(tempfile.mkdtemp(prefix='upgrade-', dir=self.root))
        for name in self.files:
            shutil.copyfile(self.config / name, directory / name, follow_symlinks=False)
        require(config_manifest(directory) == self.files, '配置备份不一致')
        self.dump(directory / 'database.sql.gz')
        checks = {**self.files, 'database.sql.gz': digest(directory / 'database.sql.gz')}
        (directory / 'SHA256SUMS').write_text(''.join(f'{v}  {k}\n' for k, v in checks.items()))
        subprocess.run(['sha256sum', '--check', '--status', 'SHA256SUMS'], cwd=directory, check=True)
        self.fence()
        require(self.phase() == phase, '备份期间迁移状态已改变')
        require(config_manifest(self.config) == self.files, '备份期间配置已改变')
        (directory / 'COMPLETE').touch(exist_ok=False)
        print('备份校验通过，备份编号：' + directory.name)
        if phase != 'active':
            expires = dt.datetime.now(dt.timezone.utc) + dt.timedelta(minutes=10)
            proof = dict(database_id=self.identity, nodes=[self.node], old_fenced=True, expires=expires.isoformat())
            # Place by hard link on the same filesystem: never replace a proof.
            source = self.work / 'proof'
            source.write_text(json.dumps(proof))
            os.link(source, self.config / 'endpoint-upgrade.json')

    def verify(self):
        deadline = time.monotonic() + 310
        while True:
            phase = self.phase()
            if phase == 'active':
                require(self.workers() == [self.node], '就绪实例与预期节点不一致')
                return
            require(phase in ('legacy', 'prepared') and time.monotonic() < deadline, '端点迁移未激活')
            time.sleep(3)


if __name__ == '__main__':
    os.umask(0o077)
    try:
        action, config, work = sys.argv[1:]
        job = Upgrade(Path(config), Path(work))
        if action != 'pause':
            require(json.loads((job.work / 'binding').read_text()) == job.binding, '升级期间配置或目标变化')
        {'pause': job.pause, 'backup': job.backup, 'verify': job.verify}[action]()
    except RuntimeError as error:
        sys.exit(str(error))
    except Exception:
        sys.exit('本机升级检查失败，请核对私有配置、隔离控制、数据库及备份权限。')
