import js from '@eslint/js'
import globals from 'globals'
import jsxA11y from 'eslint-plugin-jsx-a11y'
import reactHooks from 'eslint-plugin-react-hooks'
import tseslint from 'typescript-eslint'

export default tseslint.config(
  {
    ignores: [
      '.next/**',
      'out/**',
      'node_modules/**',
      'csp/**',
      'coverage/**',
      'playwright-report/**',
      'test-results/**',
      'next-env.d.ts',
      'public/**',
    ],
  },
  js.configs.recommended,
  ...tseslint.configs.strictTypeChecked,
  ...tseslint.configs.stylisticTypeChecked,
  jsxA11y.flatConfigs.strict,
  reactHooks.configs.flat.recommended,
  {
    languageOptions: {
      globals: { ...globals.browser },
      parserOptions: { projectService: true, tsconfigRootDir: import.meta.dirname },
    },
    rules: {
      // Message bodies and every other string reach the DOM as React text,
      // never as markup. The only HTML sink is the sandboxed viewer iframe.
      'no-restricted-syntax': [
        'error',
        {
          selector: "JSXAttribute[name.name='dangerouslySetInnerHTML']",
          message: 'dangerouslySetInnerHTML is forbidden: render mail in the sandboxed viewer.',
        },
        {
          selector: "ThrowStatement > NewExpression[callee.name='Error']",
          message: 'Throw userError(): ErrorNote hides the message of any other error.',
        },
        {
          selector: "MemberExpression[property.name='innerHTML']",
          message: 'innerHTML is forbidden (Trusted Types).',
        },
        {
          selector: "MemberExpression[property.name='outerHTML']",
          message: 'outerHTML is forbidden (Trusted Types).',
        },
        {
          selector: "MemberExpression[object.name='localStorage']",
          message: 'Nothing is stored in localStorage: sessions live in an HttpOnly cookie.',
        },
        {
          selector: "MemberExpression[object.name='sessionStorage']",
          message: 'Nothing is stored in sessionStorage: sessions live in an HttpOnly cookie.',
        },
        {
          selector: "MemberExpression[object.property.name='localStorage']",
          message: 'Nothing is stored in localStorage.',
        },
        {
          selector: "MemberExpression[object.property.name='sessionStorage']",
          message: 'Nothing is stored in sessionStorage.',
        },
      ],
      'no-eval': 'error',
      'no-implied-eval': 'error',
      'no-new-func': 'error',
      '@typescript-eslint/restrict-template-expressions': ['error', { allowNumber: true }],
      '@typescript-eslint/no-misused-promises': [
        'error',
        { checksVoidReturn: { attributes: false } },
      ],
    },
  },
  {
    files: ['**/*.mjs', '*.config.ts', 'scripts/**', 'e2e/mock-server.mjs'],
    languageOptions: { globals: { ...globals.node } },
  },
  {
    files: ['**/*.mjs', '*.config.ts', 'scripts/**'],
    ...tseslint.configs.disableTypeChecked,
  },
  {
    files: ['tests/**', 'e2e/**'],
    rules: {
      '@typescript-eslint/no-non-null-assertion': 'off',
      '@typescript-eslint/no-unnecessary-condition': 'off',
    },
  },
)
