from services.payments.payments_client.client import charge

def notify(order):
    charge(order)
