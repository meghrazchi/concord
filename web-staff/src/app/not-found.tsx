import Link from 'next/link'

export default function NotFound() {
  return (
    <main id="main" className="grid min-h-screen place-items-center p-6">
      <div>
        <h1 className="text-2xl font-bold">Page not found</h1>
        <p className="mt-2">
          <Link href="/" className="font-medium text-blue-800 underline">
            Go to the staff console
          </Link>
        </p>
      </div>
    </main>
  )
}
