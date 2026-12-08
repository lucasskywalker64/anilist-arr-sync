import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from unittest.mock import patch


class ReleaseAutomation(unittest.TestCase):
    def module(self):
        spec = importlib.util.spec_from_file_location('release', Path(__file__).with_name('release.py'))
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        return module

    def extract_step_script(self, workflow_name, step_id):
        workflow = Path(__file__).resolve().parents[1] / '.github/workflows' / workflow_name
        lines = workflow.read_text(encoding='utf-8').splitlines()
        step_marker = f'        id: {step_id}'
        try:
            start = lines.index(step_marker)
        except ValueError as exc:
            raise AssertionError(f'Missing step id {step_id!r} in {workflow_name}') from exc
        run_index = None
        for idx in range(start + 1, len(lines)):
            if lines[idx] == '        run: |':
                run_index = idx
                break
            if lines[idx].startswith('      - ') or (lines[idx] and not lines[idx].startswith(' ')):
                break
        if run_index is None:
            raise AssertionError(f'Missing run block for step {step_id!r} in {workflow_name}')
        body = []
        for line in lines[run_index + 1:]:
            if line == '' or line.startswith('          '):
                body.append(line)
            else:
                break
        return textwrap.dedent('\n'.join(body)) + '\n'

    def workflow_identity_runner(self, workflow_name, fixtures, base_env, cwd=None):
        script = self.extract_step_script(workflow_name, 'identity')
        pwsh = shutil.which('pwsh')
        if not pwsh:
            self.skipTest('pwsh is not available')
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        script_path = Path(temp.name, 'validate.ps1')
        script_path.write_text(fixtures + script, encoding='utf-8')
        output, environment = Path(temp.name, 'output'), Path(temp.name, 'env')

        def run_case(overrides):
            output.write_text('', encoding='utf-8')
            environment.write_text('', encoding='utf-8')
            env = {**base_env, 'GITHUB_OUTPUT': str(output), 'GITHUB_ENV': str(environment)}
            for key, value in overrides.items():
                if value is None:
                    env.pop(key, None)
                else:
                    env[key] = value
            return subprocess.run(
                [pwsh, '-NoProfile', '-File', str(script_path)],
                cwd=cwd,
                capture_output=True,
                text=True,
                env=env,
            )

        return run_case, output, environment

    def test_prerelease_feature_flags_tag_format_and_credentials_fail_closed(self):
        flags = ['RELEASE_PUBLISH_GHCR', 'RELEASE_PUBLISH_DOCKERHUB']
        fixtures = (
            "function git {\n"
            "  if ($args[0] -eq 'rev-parse') { '0' * 40; $global:LASTEXITCODE = 0; return }\n"
            "  if ($args[0] -eq 'merge-base') {\n"
            "    if ($env:FIXTURE_NOT_DEVELOP -eq '1') { $global:LASTEXITCODE = 1 } else { $global:LASTEXITCODE = 0 }\n"
            "    return\n"
            "  }\n"
            "  $global:LASTEXITCODE = 0\n"
            "}\n"
        )
        base_env = {
            **os.environ,
            'TAG': 'v1.1.0-rc.1',
            'PUBLIC_SOURCE': 'true',
            'MINISIGN_PUBLIC_KEY': 'pubkey',
            'MINISIGN_PRIVATE_KEY': 'privkey',
            'MINISIGN_PASSWORD': 'password',
            **{flag: 'false' for flag in flags},
        }
        for secret in ['DOCKERHUB_USERNAME', 'DOCKERHUB_TOKEN', 'FIXTURE_NOT_DEVELOP']:
            base_env.pop(secret, None)

        run_case, output, environment = self.workflow_identity_runner('release-prerelease.yml', fixtures, base_env)

        for valid_tag in ['v0.1.0-rc.1', 'v1.1.0-rc.12']:
            with self.subTest(valid_tag=valid_tag):
                result = run_case({'TAG': valid_tag})
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn(f'version={valid_tag}\n', output.read_text(encoding='utf-8'))
                env_text = environment.read_text(encoding='utf-8')
                self.assertIn('RELEASE_MODE=prerelease\n', env_text)
                self.assertIn(f'GORELEASER_CURRENT_TAG={valid_tag}\n', env_text)

        for bad_tag in ['v1.1.0', 'v1.1.0-rc.0', 'v1.1.0-rc.01', 'v1.1.0-RC.1', 'v1.1.0-beta.1', 'v1.1.0-nightly.20261116.1']:
            with self.subTest(bad_tag=bad_tag):
                self.assertNotEqual(run_case({'TAG': bad_tag}).returncode, 0)

        self.assertNotEqual(run_case({'FIXTURE_NOT_DEVELOP': '1'}).returncode, 0)

        for flag in flags:
            for bad in [None, 'yes', 'TRUE', 'FALSE']:
                with self.subTest(flag=flag, bad=bad):
                    self.assertNotEqual(run_case({flag: bad}).returncode, 0)

        creds = {'DOCKERHUB_USERNAME': 'user', 'DOCKERHUB_TOKEN': 'tok'}
        self.assertEqual(run_case({'RELEASE_PUBLISH_DOCKERHUB': 'true', **creds}).returncode, 0)
        for missing in creds:
            partial = {k: v for k, v in creds.items() if k != missing}
            self.assertNotEqual(run_case({'RELEASE_PUBLISH_DOCKERHUB': 'true', **partial}).returncode, 0)

    def test_production_feature_flags_and_conditional_credentials_fail_closed(self):
        flags = [
            'RELEASE_SIGN_WINDOWS', 'RELEASE_PUBLISH_GHCR', 'RELEASE_PUBLISH_DOCKERHUB',
        ]
        work_dir = tempfile.TemporaryDirectory()
        self.addCleanup(work_dir.cleanup)
        work_root = Path(work_dir.name)
        (work_root / 'packaging').mkdir()
        shutil.copy2(Path(__file__).with_name('release.py'), work_root / 'packaging/release.py')
        changelog = work_root / 'CHANGELOG.md'
        valid_changelog = '# Changelog\n\n## [v0.1.0] - 2026-11-27\n\n### Added\n- Initial release.\n'
        changelog.write_text(valid_changelog, encoding='utf-8')

        fixtures = (
            "function git {\n"
            "  if ($args[0] -eq 'rev-parse') { '0' * 40; $global:LASTEXITCODE = 0; return }\n"
            "  if ($args[0] -eq 'merge-base') {\n"
            "    if ($env:FIXTURE_NOT_MAIN -eq '1') { $global:LASTEXITCODE = 1 } else { $global:LASTEXITCODE = 0 }\n"
            "    return\n"
            "  }\n"
            "  $global:LASTEXITCODE = 0\n"
            "}\n"
            "function python3 { & $env:FIXTURE_PYTHON @args }\n"
        )
        base_env = {
            **os.environ,
            'FIXTURE_PYTHON': sys.executable,
            'TAG': 'v0.1.0',
            'PUBLIC_SOURCE': 'true',
            'MINISIGN_PUBLIC_KEY': 'pubkey',
            'MINISIGN_PRIVATE_KEY': 'privkey',
            'MINISIGN_PASSWORD': 'password',
            **{flag: 'false' for flag in flags},
        }
        for secret in [
            'SIGNPATH_API_TOKEN', 'SIGNPATH_ORGANIZATION_ID', 'SIGNPATH_PROJECT_SLUG',
            'SIGNPATH_SIGNING_POLICY_SLUG', 'SIGNPATH_ARTIFACT_CONFIGURATION_SLUG',
            'DOCKERHUB_USERNAME', 'DOCKERHUB_TOKEN', 'FIXTURE_NOT_MAIN',
        ]:
            base_env.pop(secret, None)

        run_case, output, environment = self.workflow_identity_runner(
            'release-production.yml', fixtures, base_env, cwd=work_root,
        )

        result = run_case({})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('sign_windows=false\n', output.read_text(encoding='utf-8'))
        env_text = environment.read_text(encoding='utf-8')
        self.assertIn('RELEASE_MODE=production\n', env_text)
        self.assertIn('RELEASE_VERSION=v0.1.0\n', env_text)
        self.assertIn('GORELEASER_CURRENT_TAG=v0.1.0\n', env_text)

        self.assertNotEqual(run_case({'FIXTURE_NOT_MAIN': '1'}).returncode, 0)
        for bad_tag in ['v0.1.0-rc.1', 'v01.0.0', '0.1.0']:
            with self.subTest(bad_tag=bad_tag):
                self.assertNotEqual(run_case({'TAG': bad_tag}).returncode, 0)

        bad_changelogs = [
            ('missing-file', None),
            ('missing-version', '# Changelog\n\n## [v1.0.0] - 2026-11-27\n\n- Other.\n'),
            ('prerelease-mismatch', '# Changelog\n\n## [v0.1.0-rc.1] - 2026-11-27\n\n- RC.\n'),
            ('empty', '# Changelog\n\n## [v0.1.0] - 2026-11-27\n\n## [v0.0.9]\n\n- Old.\n'),
            ('only-links', '# Changelog\n\n## [v0.1.0]\n\n[v0.1.0]: https://example.com\n'),
            ('duplicate', '# Changelog\n\n## [v0.1.0]\n\n- One.\n\n## [v0.1.0]\n\n- Two.\n'),
        ]
        for label, content in bad_changelogs:
            with self.subTest(changelog=label):
                if content is None:
                    changelog.unlink(missing_ok=True)
                else:
                    changelog.write_text(content, encoding='utf-8')
                self.assertNotEqual(run_case({}).returncode, 0)
        changelog.write_text(valid_changelog, encoding='utf-8')

        for flag in flags:
            for bad in [None, 'yes', 'TRUE', 'FALSE']:
                with self.subTest(flag=flag, bad=bad):
                    self.assertNotEqual(run_case({flag: bad}).returncode, 0)

        requirements = {
            'RELEASE_SIGN_WINDOWS': {
                'SIGNPATH_API_TOKEN': 'tok',
                'SIGNPATH_ORGANIZATION_ID': 'org',
                'SIGNPATH_PROJECT_SLUG': 'proj',
                'SIGNPATH_SIGNING_POLICY_SLUG': 'pol',
                'SIGNPATH_ARTIFACT_CONFIGURATION_SLUG': 'art',
            },
            'RELEASE_PUBLISH_DOCKERHUB': {'DOCKERHUB_USERNAME': 'user', 'DOCKERHUB_TOKEN': 'tok'},
        }
        for flag, creds in requirements.items():
            with self.subTest(enabled=flag):
                self.assertEqual(run_case({flag: 'true', **creds}).returncode, 0)
                for missing in creds:
                    partial = {k: v for k, v in creds.items() if k != missing}
                    self.assertNotEqual(run_case({flag: 'true', **partial}).returncode, 0)

    def test_published_containers_identity_fails_closed(self):
        flags = ['RELEASE_SIGN_WINDOWS', 'RELEASE_PUBLISH_GHCR', 'RELEASE_PUBLISH_DOCKERHUB']
        fixtures = (
            "function git {\n"
            "  if ($args[0] -eq 'rev-parse') { '0' * 40; $global:LASTEXITCODE = 0; return }\n"
            "  if ($args[0] -eq 'merge-base') {\n"
            "    if ($env:FIXTURE_NOT_MAIN -eq '1') { $global:LASTEXITCODE = 1 } else { $global:LASTEXITCODE = 0 }\n"
            "    return\n"
            "  }\n"
            "  $global:LASTEXITCODE = 0\n"
            "}\n"
        )
        base_env = {
            **os.environ,
            'TAG': 'v1.2.3',
            'PUBLIC_SOURCE': 'true',
            'MINISIGN_PUBLIC_KEY': 'pubkey',
            **{flag: 'false' for flag in flags},
        }
        for secret in ['DOCKERHUB_USERNAME', 'DOCKERHUB_TOKEN', 'FIXTURE_NOT_MAIN']:
            base_env.pop(secret, None)

        run_case, output, _ = self.workflow_identity_runner('release-containers.yml', fixtures, base_env)

        result = run_case({})
        self.assertEqual(result.returncode, 0, result.stderr)
        out_text = output.read_text(encoding='utf-8')
        self.assertIn('version=v1.2.3\n', out_text)
        self.assertIn('sign_windows=false\n', out_text)
        self.assertIn('publish_ghcr=false\n', out_text)
        self.assertIn('publish_dockerhub=false\n', out_text)

        self.assertNotEqual(run_case({'FIXTURE_NOT_MAIN': '1'}).returncode, 0)
        self.assertNotEqual(run_case({'PUBLIC_SOURCE': 'false'}).returncode, 0)
        self.assertNotEqual(run_case({'MINISIGN_PUBLIC_KEY': ''}).returncode, 0)
        for bad_tag in ['v1.2.3-rc.1', 'v01.2.3', '1.2.3']:
            with self.subTest(bad_tag=bad_tag):
                self.assertNotEqual(run_case({'TAG': bad_tag}).returncode, 0)

        for flag in flags:
            for bad in [None, 'yes', 'TRUE', 'FALSE']:
                with self.subTest(flag=flag, bad=bad):
                    self.assertNotEqual(run_case({flag: bad}).returncode, 0)

        creds = {'DOCKERHUB_USERNAME': 'user', 'DOCKERHUB_TOKEN': 'tok'}
        self.assertEqual(run_case({'RELEASE_PUBLISH_DOCKERHUB': 'true', **creds}).returncode, 0)
        for missing in creds:
            partial = {k: v for k, v in creds.items() if k != missing}
            self.assertNotEqual(run_case({'RELEASE_PUBLISH_DOCKERHUB': 'true', **partial}).returncode, 0)

    def test_release_workflows_draft_and_parallel_wiring(self):
        workflows = Path(__file__).resolve().parents[1] / '.github/workflows'
        prod = (workflows / 'release-production.yml').read_text(encoding='utf-8')
        pre = (workflows / 'release-prerelease.yml').read_text(encoding='utf-8')
        containers = (workflows / 'release-containers.yml').read_text(encoding='utf-8')

        self.assertIn('queue: max', prod)
        self.assertIn('--draft', prod)
        self.assertNotIn('release-containers.yml', prod)
        validate_idx = prod.index('packaging/release.py validate-changelog')
        self.assertLess(validate_idx, prod.index('actions/setup-go@'))
        self.assertLess(validate_idx, prod.index('actions/setup-node@'))
        self.assertLess(validate_idx, prod.index('./.github/actions/release-tools'))
        for name, text in [('production', prod), ('prerelease', pre)]:
            with self.subTest(workflow=name):
                self.assertIn('frontend-artifact: release-frontend', text)
                self.assertIn('runs-on: windows-latest', text)
                self.assertIn('windows-11-arm', text)
                self.assertIn('cmd/release finalize', text)
                self.assertNotIn('--parallelism=1', text)

        self.assertIn('release:\n    types: [published]', containers)
        self.assertIn('!github.event.release.prerelease && !github.event.release.draft', containers)
        self.assertIn('gh release download', containers)
        self.assertNotIn("github.event_name == 'workflow_call'", containers)
        self.assertIn("inputs.mode != ''", containers)
        self.assertNotIn('\nconcurrency:\n', containers)
        self.assertIn('    concurrency:\n      group: release-containers-${{ inputs.mode != \'\' && inputs.mode || \'production\' }}\n      cancel-in-progress: false\n      queue: max', containers)

    def test_ci_path_filter_routes_non_code_frontend_backend_licenses_and_unknown_paths(self):
        script = self.extract_step_script('ci.yml', 'filter')
        with tempfile.TemporaryDirectory() as temp:
            script_path = Path(temp, 'filter.py')
            script_path.write_text(script, encoding='utf-8')
            output_path = Path(temp, 'output')
            files_path = Path(temp, 'changed-files.txt')

            def run_filter(event_name, files, changed_count=None):
                output_path.write_text('', encoding='utf-8')
                files_path.write_text('\n'.join(files) + ('\n' if files else ''), encoding='utf-8')
                env = {
                    **os.environ,
                    'EVENT_NAME': event_name,
                    'PR_CHANGED_FILES': str(len(files) if changed_count is None else changed_count),
                    'GITHUB_OUTPUT': str(output_path),
                }
                result = subprocess.run([sys.executable, str(script_path)], cwd=temp, capture_output=True, text=True, env=env)
                self.assertEqual(result.returncode, 0, result.stderr)
                parsed = {}
                for line in output_path.read_text(encoding='utf-8').splitlines():
                    key, value = line.split('=', 1)
                    parsed[key] = value
                return parsed

            cases = [
                ('push-runs-all', 'push', [], None, {'web': 'true', 'go': 'true', 'licenses': 'true'}),
                ('non-code-docs-and-workflows', 'pull_request', ['docs/guide.md', 'README.md', '.github/workflows/release-production.yml', '.gitignore', '.pr_agent.toml', '.pre-commit-config.yaml'], None, {'web': 'false', 'go': 'false', 'licenses': 'false'}),
                ('ci-workflow-runs-all', 'pull_request', ['.github/workflows/ci.yml'], None, {'web': 'true', 'go': 'true', 'licenses': 'true'}),
                ('frontend-only', 'pull_request', ['web/src/App.svelte', 'tsconfig.json'], None, {'web': 'true', 'go': 'false', 'licenses': 'false'}),
                ('frontend-lockfile-runs-web-and-licenses', 'pull_request', ['web/package-lock.json'], None, {'web': 'true', 'go': 'false', 'licenses': 'true'}),
                ('backend-only', 'pull_request', ['internal/server/ui.go', 'cmd/anilist-arr-sync/main.go'], None, {'web': 'false', 'go': 'true', 'licenses': 'false'}),
                ('go-embed-is-backend', 'pull_request', ['web/embed.go', 'web/embed_test.go'], None, {'web': 'false', 'go': 'true', 'licenses': 'false'}),
                ('changelog-embed-is-backend', 'pull_request', ['CHANGELOG.md'], None, {'web': 'false', 'go': 'true', 'licenses': 'false'}),
                ('web-go-file-is-backend', 'pull_request', ['web/assets_test.go'], None, {'web': 'false', 'go': 'true', 'licenses': 'false'}),
                ('go-mod-runs-go-and-licenses', 'pull_request', ['go.mod', 'go.sum'], None, {'web': 'false', 'go': 'true', 'licenses': 'true'}),
                ('packaging-runs-licenses-only', 'pull_request', ['packaging/release.py'], None, {'web': 'false', 'go': 'false', 'licenses': 'true'}),
                ('unknown-new-path-runs-all', 'pull_request', ['scripts/new-tool.sh'], None, {'web': 'true', 'go': 'true', 'licenses': 'true'}),
                ('truncated-pr-file-list-runs-all', 'pull_request', ['README.md'], 3001, {'web': 'true', 'go': 'true', 'licenses': 'true'}),
                ('empty-pr-file-list-runs-all', 'pull_request', [], 0, {'web': 'true', 'go': 'true', 'licenses': 'true'}),
            ]
            for label, event_name, files, count, expected in cases:
                with self.subTest(case=label):
                    self.assertEqual(run_filter(event_name, files, count), expected)

        ci_text = (Path(__file__).resolve().parents[1] / '.github/workflows/ci.yml').read_text(encoding='utf-8')
        self.assertIn('ci-passed:', ci_text)
        self.assertIn('if: always()', ci_text)
        self.assertIn("TestDist_EmbedsIndexHTML|TestEmbeddedSPA_", ci_text)
        self.assertIn('previous_filename', ci_text)
        self.assertNotIn('dorny/paths-filter', ci_text)

    def test_extract_changelog_returns_matching_version_and_trims_reference_links(self):
        module = self.module()
        changelog = textwrap.dedent("""\
            # Changelog

            ## [Unreleased]

            ## [v1.1.0] - 2026-12-01

            ### Fixed
            - Fixed retry backoff.

            ## [v1.0.0] - 2026-11-27

            ### Added
            - Initial release.

            [Unreleased]: https://github.com/lucasskywalker64/anilist-arr-sync/compare/v1.1.0...HEAD
            [v1.1.0]: https://github.com/lucasskywalker64/anilist-arr-sync/compare/v1.0.0...v1.1.0
            [v1.0.0]: https://github.com/lucasskywalker64/anilist-arr-sync/releases/tag/v1.0.0
        """)
        self.assertEqual(module.extract_changelog(changelog, 'v1.1.0'), '### Fixed\n- Fixed retry backoff.')
        self.assertEqual(module.extract_changelog(changelog, 'v1.0.0'), '### Added\n- Initial release.')
        self.assertEqual(module.extract_changelog('## v1.0.0\n\n- Plain heading.\n', 'v1.0.0'), '- Plain heading.')

    def test_extract_changelog_fails_closed_on_missing_empty_duplicate_or_prerelease_headings(self):
        module = self.module()
        cases = [
            ('missing', '# Changelog\n\n## [v1.0.0] - 2026-11-27\n\n- Init.\n', 'v2.0.0'),
            ('prerelease-mismatch', '# Changelog\n\n## [v1.0.0-rc.1] - 2026-11-27\n\n- RC.\n', 'v1.0.0'),
            ('empty', '# Changelog\n\n## [v1.0.0] - 2026-11-27\n\n## [v0.9.0]\n\n- Old.\n', 'v1.0.0'),
            ('only-links', '# Changelog\n\n## [v1.0.0]\n\n[v1.0.0]: https://example.com\n', 'v1.0.0'),
            ('duplicate', '# Changelog\n\n## [v1.0.0]\n\n- One.\n\n## [v1.0.0]\n\n- Two.\n', 'v1.0.0'),
        ]
        for label, text, version in cases:
            with self.subTest(case=label):
                with self.assertRaises(ValueError):
                    module.extract_changelog(text, version)

    def test_render_and_write_release_notes_combine_changelog_with_signing_and_policy_footer(self):
        module = self.module()
        commit = 'a' * 40
        with tempfile.TemporaryDirectory() as temp:
            changelog = Path(temp, 'CHANGELOG.md')
            output = Path(temp, '.release/notes.md')
            changelog.write_text('# Changelog\n\n## [v1.0.0] - 2026-11-27\n\n### Added\n- First release.\n', encoding='utf-8')
            for sign_flag, expected_signing in [
                ('true', 'Windows artifacts have timestamped SignPath signatures.'),
                ('false', 'Windows artifacts omit Authenticode signatures for this release.'),
            ]:
                with self.subTest(sign_windows=sign_flag):
                    env = {'RELEASE_VERSION': 'v1.0.0', 'RELEASE_COMMIT': commit, 'RELEASE_SIGN_WINDOWS': sign_flag}
                    with patch.dict(os.environ, env, clear=False):
                        module.write_release_notes(output_path=output, changelog_path=changelog)
                    rendered = output.read_text(encoding='utf-8')
                    self.assertTrue(rendered.startswith('### Added\n- First release.\n\n---\n\n'))
                    self.assertIn(expected_signing, rendered)
                    self.assertIn(f'/archive/{commit}.tar.gz', rendered)
                    self.assertIn(f'/blob/{commit}/CODE_SIGNING.md', rendered)
                    self.assertIn(f'/blob/{commit}/PRIVACY.md', rendered)
                    self.assertIn(f'/blob/{commit}/SECURITY.md', rendered)

            with patch.dict(os.environ, {'RELEASE_VERSION': 'v1.0.0', 'RELEASE_COMMIT': commit, 'RELEASE_SIGN_WINDOWS': 'yes'}, clear=False):
                with self.assertRaises(ValueError):
                    module.write_release_notes(output_path=output, changelog_path=changelog)

            with self.assertRaises(ValueError):
                module.render_release_notes('v1.0.0', commit, False, changelog_path=Path(temp, 'missing.md'))

    def test_generate_and_write_prerelease_notes_use_github_notes_and_policy_footer(self):
        module = self.module()
        commit = 'a' * 40
        generated = "## What's Changed\n* fix: example by @user in #10\n"
        calls = []

        def runner(args, **kwargs):
            calls.append((args, kwargs))
            return subprocess.CompletedProcess(args, 0, stdout=json.dumps({'name': 'v1.1.0-rc.1', 'body': generated}))

        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp, '.release/notes.md')
            env = {'RELEASE_VERSION': 'v1.1.0-rc.1', 'RELEASE_COMMIT': commit}
            with patch.dict(os.environ, env, clear=False):
                module.write_prerelease_notes(output_path=output, command=runner)
            rendered = output.read_text(encoding='utf-8')

        self.assertEqual(calls, [(
            [
                'gh', 'api', '--method', 'POST',
                f'repos/{module.REPOSITORY}/releases/generate-notes',
                '-f', 'tag_name=v1.1.0-rc.1',
                '-f', f'target_commitish={commit}',
            ],
            {'stdout': subprocess.PIPE},
        )])
        self.assertTrue(rendered.startswith("## What's Changed\n* fix: example by @user in #10\n\n---\n\n"))
        self.assertIn('Windows artifacts omit Authenticode signatures for this release.', rendered)
        self.assertIn(f'/archive/{commit}.tar.gz', rendered)
        self.assertIn(f'/blob/{commit}/CODE_SIGNING.md', rendered)
        self.assertIn(f'/blob/{commit}/PRIVACY.md', rendered)
        self.assertIn(f'/blob/{commit}/SECURITY.md', rendered)

    def test_prerelease_notes_handles_empty_body_and_propagates_api_failure(self):
        module = self.module()
        commit = 'b' * 40

        def empty_runner(args, **kwargs):
            return subprocess.CompletedProcess(args, 0, stdout=json.dumps({'name': 'v1.1.0-rc.1', 'body': '   '}))

        rendered = module.generate_prerelease_notes('v1.1.0-rc.1', commit, command=empty_runner)
        self.assertTrue(rendered.startswith(f'**Full Changelog**: https://github.com/{module.REPOSITORY}/commits/v1.1.0-rc.1\n\n---\n\n'))

        def failing_runner(args, **kwargs):
            raise subprocess.CalledProcessError(1, args)

        with self.assertRaises(subprocess.CalledProcessError):
            module.generate_prerelease_notes('v1.1.0-rc.1', commit, command=failing_runner)

    def test_channel_tag_guard_blocks_moving_channel_tag_to_older_releases(self):
        module = self.module()
        ls_remote = textwrap.dedent("""\
            aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\trefs/tags/v1.0.1
            bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\trefs/tags/v1.1.0-rc.1
            cccccccccccccccccccccccccccccccccccccccc\trefs/tags/v1.1.0-rc.9
            dddddddddddddddddddddddddddddddddddddddd\trefs/tags/v1.1.0-rc.10
            eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee\trefs/tags/v9.9.9-beta.1
        """)
        tags = module.parse_ls_remote_tags(ls_remote)
        self.assertTrue(module.is_latest_channel_version('prerelease', 'v1.1.0-rc.10', tags))
        self.assertFalse(module.is_latest_channel_version('prerelease', 'v1.1.0-rc.9', tags))
        self.assertFalse(module.is_latest_channel_version('prerelease', 'v1.1.0-rc.1', tags))
        # Stable v1.1.0 supersedes v1.1.0-rc.10 on develop.
        self.assertFalse(module.is_latest_channel_version('prerelease', 'v1.1.0-rc.10', [*tags, 'v1.1.0']))
        # Production ignores prereleases when deciding :latest.
        self.assertTrue(module.is_latest_channel_version('production', 'v1.0.1', tags))
        self.assertFalse(module.is_latest_channel_version('production', 'v1.0.1', [*tags, 'v1.1.0']))
        self.assertTrue(module.is_latest_channel_version('production', 'v1.1.0', [*tags, 'v1.1.0', 'v1.2.0-rc.1']))

        with self.assertRaises(ValueError):
            module.is_latest_channel_version('prerelease', 'v1.1.0', tags)
        with self.assertRaises(ValueError):
            module.is_latest_channel_version('production', 'v1.1.0-rc.1', tags)
        with self.assertRaises(ValueError):
            module.is_latest_channel_version('nightly', 'v1.1.0-rc.1', tags)


if __name__ == '__main__':
    unittest.main()
