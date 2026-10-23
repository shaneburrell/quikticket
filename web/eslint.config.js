import tsParser from '@typescript-eslint/parser';
import svelte from 'eslint-plugin-svelte';

// A small correctness set. The recommended preset flags {@html}, a11y, and
// navigation across the existing tree; this config is the one CI can run
// without a rewrite. The TypeScript parser is required so lang="ts" scripts parse.
export default [
	...svelte.configs['flat/base'],
	{
		files: ['**/*.svelte', '**/*.svelte.ts'],
		languageOptions: {
			parserOptions: {
				parser: tsParser,
				extraFileExtensions: ['.svelte']
			}
		},
		rules: {
			'svelte/infinite-reactive-loop': 'error',
			'svelte/no-at-debug-tags': 'error',
			'svelte/no-dupe-else-if-blocks': 'error',
			'svelte/no-dupe-on-directives': 'error',
			'svelte/no-dupe-style-properties': 'error',
			'svelte/no-dupe-use-directives': 'error',
			'svelte/no-export-load-in-svelte-module-in-kit-pages': 'error',
			'svelte/no-unused-svelte-ignore': 'error',
			'svelte/valid-each-key': 'error',
			'svelte/valid-prop-names-in-kit-pages': 'error'
		}
	},
	{
		ignores: [
			'build/**',
			'.svelte-kit/**',
			'node_modules/**',
			'src/lib/api/schema.d.ts',
			'playwright-report/**',
			'test-results/**'
		]
	}
];
