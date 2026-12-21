import { PageHeader, Card } from '../../components/ui'

// Placeholder: the user view (own sandboxes via /api/e2b) is not built yet.
export default function UserHome() {
  return (
    <>
      <PageHeader title="My sandboxes" />
      <Card>
        <p className="text-sm text-base-content/70">The user view is not available yet.</p>
      </Card>
    </>
  )
}
