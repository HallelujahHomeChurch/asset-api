import test_no_cloud  # Block real Azure in every child process.
"""Offline coverage for config routing, env ownership and same-image deployment."""
import copy
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location('runtime_env', ROOT / 'scripts/runtime_env.py')
runtime = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runtime)


class RuntimeEnvironmentTests(unittest.TestCase):
    def manifest(self, resource, entries):
        value = {'resources': {name: {} for name in runtime.RESOURCES}}
        value['resources'][resource] = entries
        return value

    def test_live_handoff_is_scoped_to_the_live_job(self):
        for resource, value in [('asset-api', {'value': 'event'}),
                                ('asset-recording-preview', {'value': 'session'}),
                                ('asset-recording-live', {'secretRef': 'other'}),
                                ('asset-recording-live', {'value': 'invalid'})]:
            with self.assertRaises(ValueError):
                runtime.parse(json.dumps(self.manifest(resource, {'ASSET_RECORDING_LIVE_OWNER_MODE': value})))
        for value in [None, {'value': 'session'}, {'value': 'event'}]:
            runtime.parse(json.dumps(self.manifest('asset-recording-live', {'ASSET_RECORDING_LIVE_OWNER_MODE': value})))

    def test_live_job_mode_switch_normalizes_patch_and_readback(self):
        target = 'asset-recording-live'
        mode = 'ASSET_RECORDING_LIVE_OWNER_MODE'
        for before, after in [('session', 'event'), ('event', 'session')]:
            with self.subTest(after=after):
                desired = self.manifest(target, {mode: {'value': after}})
                template = {'containers': [{'imageType': 'ContainerImage',
                                            'image': 'alive.azurecr.io/alive/fixture@sha256:' + 'a' * 64,
                                            'env': [{'name': mode, 'value': before}]}],
                            'initContainers': [{'name': 'init', 'imageType': 'ContainerImage'}]}
                job = {'id': '/subscriptions/abcd/resourceGroups/alive/providers/Microsoft.App/jobs/' + target,
                       'properties': {'template': template, 'provisioningState': 'Succeeded'}}
                applied = copy.deepcopy(job)
                applied['properties']['template']['containers'][0]['env'][0]['value'] = after
                env = {'GITHUB_REF': 'refs/heads/main', 'RUNTIME_ENV_BASE_SHA': 'b' * 40}
                with patch.dict(os.environ, env), patch.object(runtime, 'is_current_main', return_value=True), \
                        patch.object(runtime, 'load', return_value=desired['resources']), \
                        patch.object(runtime.subprocess, 'check_output', return_value=json.dumps(desired)), \
                        patch.object(runtime, 'az', side_effect=[job, job, applied]), \
                        patch.object(runtime.time, 'sleep') as sleep, patch.object(runtime, 'patch_template') as update:
                    runtime.deploy()
                sleep.assert_called_once_with(5)
                sent = update.call_args.args[1]
                self.assertEqual(sent['containers'][0]['env'], [{'name': mode, 'value': after}])
                for kind in ('containers', 'initContainers'):
                    self.assertNotIn('imageType', sent[kind][0])
                    self.assertIn('imageType', template[kind][0])

    def test_unknown_image_type_is_not_silently_removed(self):
        for kind in ('containers', 'initContainers'):
            with self.assertRaisesRegex(ValueError, 'image type'):
                runtime.writable_template({kind: [{'imageType': 'Unknown'}]})

    def test_schema_rejects_invalid_env_objects(self):
        target = next(iter(runtime.RESOURCES))
        overrides = {'POOL': {'value': '20'}, 'TOKEN': {'secretRef': 'existing'}, 'OLD': None}
        self.assertEqual(runtime.parse(json.dumps(self.manifest(target, overrides)))[target], overrides)
        for value in [20, '20', {'value': 'secretref:wrong'}, {'secretRef': 'not valid'}, {'value': 'x', 'secretRef': 'x'}]:
            with self.subTest(value=value), self.assertRaises(ValueError):
                runtime.parse(json.dumps(self.manifest(target, {'POOL': value})))

    def test_release_artifact_identity_cannot_be_overridden_or_removed(self):
        target = next(iter(runtime.RESOURCES))
        for value in ({'value': 'operator-value'}, {'secretRef': 'existing'}, None):
            with self.subTest(value=value), self.assertRaisesRegex(ValueError, 'reserved'):
                runtime.parse(json.dumps(self.manifest(target, {'RELEASE': value})))

    def test_command_merges_once_without_shell_and_null_removes(self):
        # CLI options are separated from env args; shell-looking values remain one argv element.
        command = ['az', 'containerapp', 'update', '--image', 'same-image', '--set-env-vars', 'POOL=5', 'KEEP=yes', '--remove-env-vars', 'RETAIN', '--output', 'none']
        result = runtime.arguments(command, {'POOL': {'value': '20'}, 'RETAIN': {'value': '$(never-run)'}, 'OLD': None})
        self.assertEqual(result.count('--set-env-vars'), 1)
        self.assertEqual(result.count('--remove-env-vars'), 1)
        self.assertIn('POOL=20', result)
        self.assertIn('KEEP=yes', result)
        self.assertIn('RETAIN=$(never-run)', result)
        self.assertEqual(result[-2:], ['--remove-env-vars', 'OLD'])
        self.assertEqual(result[result.index('--image') + 1], 'same-image')

    def deploy_fixture(self, kind='app', multiple=False, unchanged=False, stale=False, invalid_ref=False, prefixed_ref=False):
        target = next(name for name, value in runtime.RESOURCES.items() if value == kind)
        new = self.manifest(target, {'POOL': {'value': '20'}, 'OLD': None})
        # Identical previous manifest proves convergence after a skipped older run.
        old = copy.deepcopy(new)
        image = 'alive.azurecr.io/alive/fixture@sha256:' + 'a' * 64
        template = {'containers': [{'name': target, 'image': image,
                     'env': [{'name': 'KEEP', 'value': 'retained'}, {'name': 'POOL', 'value': '20' if unchanged else '5'}],
                     'resources': {'cpu': 0.5, 'memory': '1Gi'}, 'command': ['server'],
                     'probes': [{'type': 'Liveness', 'tcpSocket': {'port': 8080}}]}],
                    'scale': {'minReplicas': 1, 'maxReplicas': 2}, 'revisionSuffix': 'serving'}
        if invalid_ref:
            new['resources'][target]['TOKEN'] = {'secretRef': 'unprovisioned'}
        current = {'id': '/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/alive/providers/Microsoft.App/' + ('jobs' if kind == 'job' else 'containerApps') + '/' + target,
                   'properties': {'configuration': {'activeRevisionsMode': 'Multiple' if multiple else 'Single', 'secrets': []},
                                  'latestReadyRevisionName': target + '--ready', 'template': copy.deepcopy(template)}}
        if kind == 'app':
            # Current app template deliberately differs from the serving revision.
            current['properties']['template']['containers'][0]['image'] = 'wrong-current-image'
            current['properties']['template']['scale']['minReplicas'] = 99
        if prefixed_ref:
            template['containers'][0]['env'].append({'name': 'TOKEN', 'secretRef': target + '-token'})
            current['properties']['configuration']['secrets'] = [{'name': 'token'}]
        before = copy.deepcopy(template)
        calls = []
        def az(*args):
            calls.append(args)
            if args[:3] == ('containerapp', 'revision', 'show'):
                return {'properties': {'template': template}}
            if args[:3] == ('containerapp', 'revision', 'list'):
                return [{'name': target + '--ready', 'properties': {'trafficWeight': 100, 'template': template}}]
            return current
        env = {'GITHUB_REF': 'refs/heads/main', 'RUNTIME_ENV_BASE_SHA': 'b' * 40,
               'GITHUB_RUN_ID': '12', 'GITHUB_RUN_ATTEMPT': '1'}
        with patch.dict(os.environ, env), patch.object(runtime, 'is_current_main', return_value=not stale), patch.object(runtime, 'load', return_value=new['resources']), patch.object(runtime.subprocess, 'check_output', return_value=json.dumps(old)), patch.object(runtime, 'az', side_effect=az), patch.object(runtime, 'patch_template') as update, patch.object(runtime, 'wait_for_template') as wait:
            if invalid_ref:
                with self.assertRaisesRegex(ValueError, 'not provisioned'):
                    runtime.deploy()
                update.assert_not_called()
                return
            runtime.deploy()
        self.assertEqual(template, before)
        if stale or unchanged:
            update.assert_not_called()
            wait.assert_not_called()
            if stale:
                self.assertEqual(calls, [])
            return
        update.assert_called_once()
        result = update.call_args.args[1]
        expected = copy.deepcopy(before)
        expected['containers'][0]['env'] = [{'name': 'KEEP', 'value': 'retained'}, {'name': 'POOL', 'value': '20'}]
        if prefixed_ref:
            expected['containers'][0]['env'].insert(1, {'name': 'TOKEN', 'secretRef': 'token'})
        if kind == 'app':
            expected['revisionSuffix'] = 'env-12-1'
        self.assertEqual(result, expected)
        wait.assert_called_once()
        self.assertTrue(all('start' not in call for call in calls))
        if multiple:
            traffic = [call for call in calls if call[:3] == ('containerapp', 'ingress', 'traffic')]
            self.assertEqual([call[-1] for call in traffic], [target + '--ready=100', target + '--env-12-1=100'])

    def test_full_serving_template_preserved_and_old_desired_values_converge(self):
        self.deploy_fixture()

    def test_job_config_preserves_template_without_start(self):
        self.deploy_fixture(kind='job')

    def test_revision_prefixed_secret_ref_resolves_only_to_existing_secret(self):
        self.deploy_fixture(prefixed_ref=True)

    def test_multiple_revision_traffic_uses_serving_template(self):
        self.deploy_fixture(multiple=True)

    def test_unchanged_env_skips_patch(self):
        self.deploy_fixture(unchanged=True)

    def test_stale_run_skips_all_azure_calls(self):
        self.deploy_fixture(stale=True)

    def test_unknown_secret_ref_fails_before_patch(self):
        self.deploy_fixture(invalid_ref=True)

    def test_patch_body_is_stdin_not_argv(self):
        with patch.object(runtime.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0)) as run:
            runtime.patch_template('/resource', {'containers': [{'env': [{'name': 'SENSITIVE', 'value': 'private-marker'}]}]})
        args, kwargs = run.call_args
        self.assertIn('@/dev/stdin', args[0])
        self.assertNotIn('private-marker', ' '.join(args[0]))
        self.assertIn('private-marker', kwargs['input'])
        self.assertTrue(kwargs['capture_output'])

    def test_key_deletion_fails_before_any_azure_update(self):
        target = next(iter(runtime.RESOURCES))
        old = self.manifest(target, {'POOL': {'value': '5'}})
        new = self.manifest(target, {})
        env = {'GITHUB_REF': 'refs/heads/main', 'RUNTIME_ENV_BASE_SHA': 'b' * 40}
        with patch.dict(os.environ, env), patch.object(runtime, 'is_current_main', return_value=True), patch.object(runtime, 'load', return_value=new['resources']), patch.object(runtime.subprocess, 'check_output', return_value=json.dumps(old)), patch.object(runtime, 'az') as az:
            with self.assertRaisesRegex(ValueError, 'explicit null'):
                runtime.deploy()
            az.assert_not_called()

    def test_workflow_uses_owner_identity_gate_and_only_deploy_lock(self):
        import re
        workflow = (ROOT / '.github/workflows/runtime-env.yml').read_text()
        owner_file = 'release-production.yml' if ROOT.name == 'account-api' else 'release.yml'
        owner = (ROOT / '.github/workflows' / owner_file).read_text()
        deploy = owner.split('  deploy:\n', 1)[1].split('    steps:', 1)[0]
        configure = workflow.split('  configure:\n', 1)[1]
        expected = re.search(r'^    environment: (.+)$', deploy, re.M)
        actual = re.search(r'^    environment: (.+)$', configure, re.M)
        self.assertEqual(actual.group(1) if actual else None, expected.group(1) if expected else None)
        gate = "vars.PRODUCTION_DEPLOY_ENABLED == 'true'"
        self.assertEqual(gate in configure, gate in deploy)
        self.assertIn('queue: max', configure)
        self.assertIn('queue: max', owner.split('jobs:', 1)[0])
        self.assertNotIn('concurrency:', workflow.split('  configure:\n', 1)[0])
        self.assertEqual(re.search(r'group: (.+)', configure)[1], re.search(r'group: (.+)', owner)[1])

    def test_normal_release_refreshes_latest_settings_before_preflight(self):
        target = next(iter(runtime.RESOURCES))
        desired = self.manifest(target, {'POOL': {'value': '30'}})
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'GITHUB_REF': 'refs/heads/main'}), patch.object(runtime, 'SOURCE', Path(directory) / 'manifest.json'), patch.object(runtime, 'main_manifest', return_value=(desired['resources'], 'a' * 40)):
            runtime.refresh()
            self.assertEqual(runtime.load(), desired['resources'])
        owner_file = 'release-production.yml' if ROOT.name == 'account-api' else 'release.yml'
        owner = (ROOT / '.github/workflows' / owner_file).read_text()
        for job in ('plan', 'deploy'):
            if '  ' + job + ':\n' not in owner:
                continue
            import re
            block = re.split(r'\n  [A-Za-z0-9_-]+:', owner.split('  ' + job + ':\n', 1)[1])[0]
            self.assertLess(block.index('scripts/runtime_env.py refresh'), block.index('azure/login@'))

    def test_freshness_compares_manifest_not_main_commit(self):
        import base64
        import io
        target = next(iter(runtime.RESOURCES))
        desired = self.manifest(target, {'POOL': {'value': '20'}})
        env = {'GITHUB_REPOSITORY': 'HallelujahHomeChurch/fixture', 'GH_TOKEN': 'fixture'}
        with patch.dict(os.environ, env), patch.object(runtime, 'load', return_value=desired['resources']):
            for same in (True, False):
                remote = desired if same else self.manifest(target, {'POOL': {'value': '30'}})
                response = io.BytesIO(json.dumps({'content': base64.b64encode(json.dumps(remote).encode()).decode()}).encode())
                with patch.object(runtime.urllib.request, 'urlopen', return_value=response):
                    self.assertEqual(runtime.is_current_main(), same)

    def test_deploy_routing_has_exactly_one_writer_for_mixed_paths(self):
        target = next(iter(runtime.RESOURCES))
        repo = ROOT.name
        test_path = 'scripts/release-static.test.sh' if repo == 'notification-api' else 'scripts/test-release-workflow.sh'
        workflow_path = '.github/workflows/release-production.yml' if repo == 'account-api' else '.github/workflows/release.yml'
        # Expected existing release policy: Account mixed source remains manual.
        fast = {
            'account-api': [True, True, True, False, False],
            'operations-api': [True, True, True, False, False],
            'asset-api': [True, True, True, True, False],
            'notification-api': [True, True, True, True, False],
            'engagement-api': [True, True, False, False, False],
        }[repo]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            files = ['.github/scripts/ci-agent-docs.py', '.github/scripts/ci-runtime-env.py', 'scripts/runtime_env.py', workflow_path]
            for name in files:
                destination = root / name
                destination.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(ROOT / name, destination)
            (root / 'infra').mkdir()
            manifest = root / 'infra/runtime-env.json'
            manifest.write_text(json.dumps(self.manifest(target, {})))
            def git(*args):
                return subprocess.check_output(['git', *args], cwd=root, stderr=subprocess.DEVNULL, text=True).strip()
            git('init'); git('config', 'user.name', 'Fixture'); git('config', 'user.email', 'fixture@example.invalid')
            test_file = root / test_path
            test_file.parent.mkdir(parents=True, exist_ok=True)
            test_file.write_text('#!/bin/sh\n')
            test_file.chmod(0o755)
            git('add', '.'); git('commit', '-qm', 'baseline'); base = git('rev-parse', 'HEAD')
            cases = [(path, expected, 'modify') for path, expected in zip([None, 'README.md', test_path, workflow_path, 'internal/feature.go'], fast)]
            cases += [('SECURITY.md', True, 'modify'), ('docs/review.md', True, 'modify')]
            cases += [(test_path, fast[2], 'delete'), (test_path, fast[2], 'add')]
            for path, expected, action in cases:
                git('reset', '--hard', base); git('clean', '-fd')
                case_base = base
                if action == 'add':
                    git('rm', test_path); git('commit', '-qm', 'without companion'); case_base = git('rev-parse', 'HEAD')
                manifest.write_text(json.dumps(self.manifest(target, {'POOL': {'value': '20'}})))
                if path:
                    file = root / path; file.parent.mkdir(parents=True, exist_ok=True)
                    if action == 'delete':
                        file.unlink()
                    else:
                        file.write_text((file.read_text() if file.exists() else '') + '\n# fixture\n')
                        if path.endswith('.sh'): file.chmod(0o755)
                git('add', '.'); git('commit', '-qm', 'change')
                command = ['python3', '.github/scripts/ci-runtime-env.py']
                args = ['push', case_base, git('rev-parse', 'HEAD')]
                self.assertEqual(subprocess.check_output(command + ['deploy'] + args, cwd=root, text=True).strip(), 'config_only=' + str(expected).lower(), path)
                # All mixed cases retain application CI regardless of deploy owner.
                self.assertEqual(subprocess.check_output(command + args, cwd=root, text=True).strip(), 'config_only=' + str(path is None).lower(), path)

    def test_classifier_accepts_only_exact_owned_manifest_diff(self):
        target = next(iter(runtime.RESOURCES))
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in ['.github/scripts/ci-agent-docs.py', '.github/scripts/ci-runtime-env.py', 'scripts/runtime_env.py']:
                destination = root / name
                destination.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(ROOT / name, destination)
            (root / 'infra').mkdir()
            manifest = root / 'infra/runtime-env.json'
            def git(*args):
                return subprocess.check_output(['git', *args], cwd=root, stderr=subprocess.DEVNULL, text=True).strip()
            git('init'); git('config', 'user.name', 'Fixture'); git('config', 'user.email', 'fixture@example.invalid')
            manifest.write_text(json.dumps(self.manifest(target, {'POOL': {'value': '5'}})))
            git('add', '.'); git('commit', '-qm', 'baseline'); base = git('rev-parse', 'HEAD')
            def classify():
                return subprocess.check_output(['python3', '.github/scripts/ci-runtime-env.py', 'push', base, git('rev-parse', 'HEAD')], cwd=root, text=True).strip()
            manifest.write_text(json.dumps(self.manifest(target, {'POOL': {'value': '20'}, 'DROP': None})))
            git('add', '.'); git('commit', '-qm', 'env')
            self.assertEqual(classify(), 'config_only=true')
            (root / 'code.go').write_text('package changed\n')
            git('add', '.'); git('commit', '-qm', 'mixed')
            self.assertEqual(classify(), 'config_only=false')
            git('reset', '--hard', base)
            manifest.write_text(json.dumps(self.manifest(target, {})))
            git('add', '.'); git('commit', '-qm', 'drop ownership')
            result = subprocess.run(['python3', '.github/scripts/ci-runtime-env.py', 'push', base, git('rev-parse', 'HEAD')], cwd=root, capture_output=True)
            self.assertNotEqual(result.returncode, 0)


    def test_cli_rejects_deleted_ownership_even_with_code_change(self):
        import shutil
        root=Path(__file__).resolve().parents[1]
        with tempfile.TemporaryDirectory() as directory:
            fixture=Path(directory)
            for name in ['.github/scripts','scripts','infra']:
                (fixture/name).mkdir(parents=True,exist_ok=True)
            for name in ['.github/scripts/ci-agent-docs.py','.github/scripts/ci-runtime-env.py','scripts/runtime_env.py','scripts/runtime-env.py']:
                if (root/name).exists():shutil.copyfile(root/name,fixture/name)
            document=json.loads((root/'infra/runtime-env.json').read_text())
            target=next(iter(document['resources']))
            document['resources'][target]['POOL']={'value':'20'}
            source=fixture/'infra/runtime-env.json';source.write_text(json.dumps(document))
            def git(*args):
                return subprocess.check_output(['git',*args],cwd=fixture,text=True,stderr=subprocess.DEVNULL).strip()
            git('init');git('config','user.name','Fixture');git('config','user.email','fixture@example.invalid')
            git('add','.');git('commit','-qm','base');base=git('rev-parse','HEAD')
            document['resources'][target]={};source.write_text(json.dumps(document));(fixture/'code.go').write_text('package fixture')
            git('add','.');git('commit','-qm','deleted ownership')
            command=(['python3','scripts/runtime-env.py','classify'] if (fixture/'scripts/runtime-env.py').exists() else ['python3','.github/scripts/ci-runtime-env.py'])
            result=subprocess.run(command+['push',base,git('rev-parse','HEAD')],cwd=fixture,capture_output=True,text=True)
            self.assertNotEqual(result.returncode,0,'Mixed changes must reject deletion instead of restoring release defaults')

    def test_platform_failures_propagate_without_exposing_values(self):
        with patch.object(runtime.subprocess, 'run', return_value=subprocess.CompletedProcess([], 1, '', 'sensitive-value')):
            with self.assertRaisesRegex(ValueError, 'values withheld') as caught:
                runtime.patch_template('/resource', {})
            self.assertNotIn('sensitive-value', str(caught.exception))
        for kind in ([], ['job']):
            with patch.object(runtime, 'az', return_value={'properties': {'provisioningState': 'Failed'}}), patch.object(runtime.time, 'sleep'):
                with self.assertRaisesRegex(ValueError, 'provisioning failed'):
                    runtime.wait_for_template('fixture', kind, {}, 'fixture--revision')

if __name__ == '__main__':
    unittest.main()
